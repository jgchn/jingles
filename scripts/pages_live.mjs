// Live updates for the public PR board (DESIGN.md 6.1), served as live.js next to the page.
//
// The page arrives as a snapshot from scripts/build_pages.py. This module keeps its boards
// current from GitHub's public REST API, without a token, so every request counts against
// the viewer's own limits:
//   - Every 30 s, one search query lists the open PRs of all watched repos. Search has its
//     own budget (10 requests a minute), separate from the core one (60 an hour).
//   - A PR that is new or whose updated_at moved costs 4 core requests: the PR, its reviews,
//     and its head commit's statuses and check runs. CI finishing doesn't move updated_at,
//     so PRs with running CI get their checks re-read every 2 minutes (2 requests).
//   - When a budget runs out, the work waits for its reset and the header says so.
// Rows are rebuilt with textContent only and links must point at github.com, matching the
// build's escaping. The pure functions are exported for tests/test_pages_live.mjs.

const API = "https://api.github.com";
export const POLL_MS = 30_000;
const CI_RECHECK_MS = 120_000;
const TICK_MS = 5_000;
const FULL_COST = 4;
const CI_COST = 2;
const FAILED = new Set(["failure", "timed_out", "cancelled", "action_required", "startup_failure"]);

// --- parsing (mirrors build_pages.py) ----------------------------------------------------

export function compile(raw) {
  return {
    ...raw,
    markerRe: new RegExp(`^(?:${raw.marker})$`),
    verdictRe: new RegExp(raw.verdict),
    mine: new Set([raw.owner, ...raw.teams.map((t) => `@${t.split("/").pop()}`)].map(lower)),
  };
}

function lower(s) {
  return s.toLowerCase();
}

export function hasMarker(body, markerRe) {
  const text = body.trimEnd();
  return text !== "" && markerRe.test(text.split(/\r\n|\r|\n/).pop().trim());
}

/** [chip class, label, detail] from the owner's latest submitted review with a marker. */
export function verdict(pr, cfg) {
  const owner = lower(cfg.owner);
  const marked = pr.reviews.filter(
    (r) => lower(r.author) === owner && hasMarker(r.body, cfg.markerRe),
  );
  if (marked.length) {
    const m = cfg.verdictRe.exec(marked.at(-1).body);
    if (!m) return ["v-none", "Reviewed", "No verdict line"];
    const [cls, label] = cfg.verdicts[m[1]];
    return [cls, label, (m[2] || "").trim()];
  }
  if (!pr.requested.length) return ["v-none", "Not reviewed yet", "No reviewer requested"];
  if (!pr.requested.some((r) => lower(r) === owner)) {
    return ["v-none", "Not reviewed yet", `Not requested from ${cfg.owner}`];
  }
  return ["v-none", "Not reviewed yet", ""];
}

/** The GraphQL statusCheckRollup state from REST statuses and check runs, or null. */
export function ciRollup(status, runs) {
  const states = [
    ...(status?.statuses ?? []).map((s) =>
      s.state === "success" ? "SUCCESS" : s.state === "pending" ? "PENDING" : "FAILURE",
    ),
    ...(runs?.check_runs ?? []).map((r) =>
      r.status !== "completed" ? "PENDING" : FAILED.has(r.conclusion) ? "FAILURE" : "SUCCESS",
    ),
  ];
  if (!states.length) return null;
  if (states.includes("FAILURE")) return "FAILURE";
  return states.includes("PENDING") ? "PENDING" : "SUCCESS";
}

/** Row keys are lowercase, since the configured repo names may differ in case from GitHub's. */
export function keyOf(repo, number) {
  return `${lower(repo)}#${number}`;
}

export function fromRest(repo, pull, reviews, ci) {
  return {
    key: keyOf(repo, pull.number),
    repo,
    number: pull.number,
    title: pull.title,
    url: pull.html_url,
    author: pull.user?.login ?? "ghost",
    draft: Boolean(pull.draft),
    created: pull.created_at,
    updated: pull.updated_at,
    sha: pull.head.sha,
    requested: [
      ...(pull.requested_reviewers ?? []).map((u) => u.login),
      ...(pull.requested_teams ?? []).map((t) => `@${t.slug}`),
    ],
    reviews: reviews
      .filter((r) => r.state !== "PENDING" && r.submitted_at)
      .sort((a, b) => (a.submitted_at < b.submitted_at ? -1 : 1))
      .map((r) => ({ author: r.user?.login ?? "ghost", body: r.body ?? "" })),
    ci,
  };
}

export function age(created, now) {
  const hours = Math.floor((now - Date.parse(created)) / 3_600_000);
  return hours >= 24 ? `${Math.floor(hours / 24)}d` : `${Math.max(hours, 0)}h`;
}

export function href(url) {
  return typeof url === "string" && url.startsWith("https://github.com/") ? url : "#";
}

/** What one row shows; renderRow turns it into elements. */
export function rowModel(pr, cfg, now) {
  const [ciCls, ciLabel] = cfg.ci[pr.ci ?? ""] ?? ["none", "No checks"];
  return {
    key: pr.key,
    number: pr.number,
    title: pr.title,
    href: href(pr.url),
    draft: pr.draft,
    author: pr.author,
    age: age(pr.created, now),
    reviewers: pr.requested.map((name) => ({ name, me: cfg.mine.has(lower(name)) })),
    ci: [ciCls, ciLabel],
    verdict: verdict(pr, cfg),
  };
}

export function searchUrl(repos) {
  const q = ["is:pr", "is:open", ...repos.map((r) => `repo:${r}`)].join(" ");
  return `${API}/search/issues?q=${encodeURIComponent(q)}&sort=updated&order=desc&per_page=100`;
}

/**
 * Compare a search result with the rows on screen (key -> updated_at). Changed means new or
 * updated later than what's shown; search can lag, so an older updated_at is ignored. Rows are
 * only removed when the result is complete.
 */
export function diffSearch(known, result) {
  const seen = new Map(
    result.items.map((it) => [keyOf(it.repository_url.split("/repos/")[1], it.number), it.updated_at]),
  );
  const changed = [...seen].filter(([k, u]) => !known.has(k) || u > known.get(k)).map(([k]) => k);
  const complete = !result.incomplete_results && result.total_count <= result.items.length;
  const removed = complete ? [...known.keys()].filter((k) => !seen.has(k)) : [];
  return { changed, removed };
}

/** One rate limit bucket, tracked from GitHub's x-ratelimit headers. */
export class Budget {
  constructor(limit) {
    this.remaining = limit;
    this.reset = 0; // ms
  }

  update(headers) {
    const remaining = headers.get("x-ratelimit-remaining");
    const reset = headers.get("x-ratelimit-reset");
    if (remaining !== null) this.remaining = Number(remaining);
    if (reset !== null) this.reset = Number(reset) * 1000;
  }

  canSpend(cost, now) {
    return this.remaining >= cost || (this.reset > 0 && now >= this.reset);
  }
}

// --- the page ----------------------------------------------------------------------------

class RateLimited extends Error {}

async function get(url, budget) {
  // no-cache revalidates instead of reusing GitHub's 60 s cached responses.
  const res = await fetch(url, { headers: { Accept: "application/vnd.github+json" }, cache: "no-cache" });
  budget.update(res.headers);
  if ((res.status === 403 || res.status === 429) && budget.remaining === 0) throw new RateLimited();
  if (!res.ok) throw new Error(`${res.status} from ${url}`);
  return res.json();
}

function el(doc, tag, cls, text) {
  const node = doc.createElement(tag);
  if (cls) node.className = cls;
  if (text !== undefined) node.textContent = text;
  return node;
}

function labeled(doc, label, inner) {
  const cell = el(doc, "div", "cell");
  cell.append(el(doc, "span", "lbl", label), inner);
  return cell;
}

function withDot(doc, tag, cls, text) {
  const node = el(doc, tag, cls);
  node.append(el(doc, "span", "dot"), text);
  return node;
}

/** The same markup as build_pages._row. */
export function renderRow(doc, m, pr) {
  const row = el(doc, "div", "row");
  row.setAttribute("role", "row");
  Object.assign(row.dataset, { pr: m.key, created: pr.created, updated: pr.updated });
  const title = el(doc, "div", "title");
  const link = el(doc, "a", "", pr.title);
  link.href = m.href;
  title.append(el(doc, "span", "num", `#${m.number}`), link);
  if (m.draft) title.append(el(doc, "span", "draft-tag", "Draft"));
  const reviewers = el(doc, "span", "reviewers");
  reviewers.append(
    ...(m.reviewers.length
      ? m.reviewers.map((r) => el(doc, "span", r.me ? "rv me" : "rv", r.name))
      : [el(doc, "span", "rv", "none yet")]),
  );
  const [vCls, vLabel, vDetail] = m.verdict;
  const verdictCell = el(doc, "div", "verdict");
  verdictCell.append(withDot(doc, "span", `chip ${vCls}`, vLabel));
  if (vDetail) verdictCell.append(el(doc, "span", "detail", vDetail));
  row.append(
    title,
    labeled(doc, "Author", el(doc, "span", "who", m.author)),
    labeled(doc, "Age", el(doc, "span", "age", m.age)),
    labeled(doc, "Review requested", reviewers),
    labeled(doc, "CI", withDot(doc, "span", `ci ${m.ci[0]}`, m.ci[1])),
    verdictCell,
  );
  return row;
}

function agoText(ms) {
  const s = Math.round(ms / 1000);
  if (s < 5) return "just now";
  return s < 60 ? `${s}s ago` : `${Math.floor(s / 60)}m ago`;
}

function clock(ms) {
  return new Date(ms).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
}

function start(doc) {
  const cfgNode = doc.getElementById("board-config");
  const pill = doc.getElementById("live");
  if (!cfgNode || !pill || typeof fetch !== "function") return;
  const cfg = compile(JSON.parse(cfgNode.textContent));
  const url = searchUrl(cfg.repos);
  const search = new Budget(10);
  const core = new Budget(60);
  const known = new Map(); // key -> updated_at on screen
  const models = new Map(); // key -> PR, for rows fetched live
  const ciChecked = new Map(); // key -> ms
  const queue = new Map(); // key -> "full" | "ci"
  const snapshotMs = Date.parse(cfg.snapshot);
  let lastPoll = 0;
  let failing = false;
  let timer = 0;
  let running = false;

  for (const row of doc.querySelectorAll(".row[data-pr]")) known.set(row.dataset.pr, row.dataset.updated);

  const rowOf = (key) => doc.querySelector(`.row[data-pr="${CSS.escape(key)}"]`);
  const boardOf = (repo) =>
    doc.querySelector(`section[data-repo="${CSS.escape(lower(repo))}"] .board`);

  function recount() {
    for (const chip of doc.querySelectorAll(".summary .chip")) {
      const cls = [...chip.classList].find((c) => c.startsWith("v-"));
      chip.querySelector("b").textContent = doc.querySelectorAll(`.board .verdict .${cls}`).length;
    }
    for (const section of doc.querySelectorAll("section[data-repo]")) {
      const board = section.querySelector(".board");
      const n = board.querySelectorAll(".row[data-pr]").length;
      section.querySelector(".repo-meta").textContent = `${n} open`;
      const empty = board.querySelector(".row.empty");
      if (n && empty) empty.remove();
      if (!n && !empty) board.append(el(doc, "div", "row empty", "No open pull requests."));
    }
  }

  function place(pr) {
    const board = boardOf(pr.repo);
    if (!board) return;
    const row = renderRow(doc, rowModel(pr, cfg, Date.now()), pr);
    const old = rowOf(pr.key);
    if (old) {
      old.replaceWith(row);
    } else {
      const after = [...board.querySelectorAll(".row[data-pr]")].find((r) => r.dataset.created > pr.created);
      board.insertBefore(row, after ?? null);
    }
    row.classList.add("flash");
    known.set(pr.key, pr.updated);
    models.set(pr.key, pr);
    ciChecked.set(pr.key, Date.now());
  }

  function drop(key) {
    rowOf(key)?.remove();
    for (const m of [known, models, ciChecked, queue]) m.delete(key);
  }

  async function refresh(key) {
    const [repo, number] = key.split("#");
    const base = `${API}/repos/${repo}`;
    const pull = await get(`${base}/pulls/${number}`, core);
    if (pull.state !== "open") return drop(key);
    const sha = pull.head.sha;
    const [reviews, status, runs] = await Promise.all([
      get(`${base}/pulls/${number}/reviews?per_page=100`, core),
      get(`${base}/commits/${sha}/status`, core),
      get(`${base}/commits/${sha}/check-runs?per_page=100`, core),
    ]);
    place(fromRest(repo, pull, reviews, ciRollup(status, runs)));
  }

  async function recheckCi(key) {
    const pr = models.get(key);
    if (!pr) return refresh(key); // a snapshot row: no head sha yet
    const base = `${API}/repos/${pr.repo}/commits/${pr.sha}`;
    const [status, runs] = await Promise.all([
      get(`${base}/status`, core),
      get(`${base}/check-runs?per_page=100`, core),
    ]);
    const ci = ciRollup(status, runs);
    if (ci === pr.ci) ciChecked.set(key, Date.now());
    else place({ ...pr, ci });
  }

  function queueCiRechecks(now) {
    for (const row of doc.querySelectorAll(".row[data-pr]")) {
      const key = row.dataset.pr;
      const last = ciChecked.get(key) ?? snapshotMs;
      if (row.querySelector(".ci.pending") && !queue.has(key) && now - last >= CI_RECHECK_MS) {
        queue.set(key, "ci");
      }
    }
  }

  async function drain() {
    for (const [key, kind] of queue) {
      if (!core.canSpend(kind === "full" ? FULL_COST : CI_COST, Date.now())) return;
      queue.delete(key);
      try {
        await (kind === "full" ? refresh(key) : recheckCi(key));
      } catch (err) {
        queue.set(key, kind); // try again next poll
        throw err;
      }
    }
  }

  function show() {
    const now = Date.now();
    let state = "live";
    let text = lastPoll ? `Live · checked ${agoText(now - lastPoll)}` : "Live · connecting";
    if (doc.hidden) {
      state = "paused";
      text = "Live updates paused while this tab is hidden";
    } else if (failing) {
      state = "error";
      text = "Live updates unavailable, retrying";
    } else if (!search.canSpend(1, now)) {
      state = "waiting";
      text = `Live updates resume at ${clock(search.reset)}`;
    } else if (queue.size && !core.canSpend(CI_COST, now)) {
      state = "waiting";
      text = `Live · ${queue.size} waiting for GitHub's rate limit until ${clock(core.reset)}`;
    }
    pill.dataset.state = state;
    pill.querySelector(".live-text").textContent = text;
    pill.hidden = false;
  }

  async function poll() {
    clearTimeout(timer);
    if (running || doc.hidden) return show();
    running = true;
    try {
      if (search.canSpend(1, Date.now())) {
        const { changed, removed } = diffSearch(known, await get(url, search));
        removed.forEach(drop);
        for (const key of changed) queue.set(key, "full");
        lastPoll = Date.now();
      }
      queueCiRechecks(Date.now());
      await drain();
      failing = false;
    } catch (err) {
      failing = !(err instanceof RateLimited);
    } finally {
      running = false;
      recount();
      show();
      timer = setTimeout(poll, POLL_MS);
    }
  }

  function tick() {
    const now = Date.now();
    for (const row of doc.querySelectorAll(".row[data-pr]")) {
      row.querySelector(".age").textContent = age(row.dataset.created, now);
    }
    show();
  }

  doc.addEventListener("visibilitychange", () => {
    const wait = POLL_MS - (Date.now() - lastPoll);
    if (doc.hidden || running) return show();
    if (wait <= 0) return poll();
    clearTimeout(timer);
    timer = setTimeout(poll, wait);
    show();
  });
  setInterval(tick, TICK_MS);
  poll();
}

if (typeof document !== "undefined") start(document);
