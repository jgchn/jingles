// Live updates and the toolbar for the public PR board (DESIGN.md 6.1), served as live.js.
//
// The page arrives as a snapshot from scripts/build_pages.py, rebuilt every few minutes
// (.github/workflows/pages-ticker.yml). This module runs its search, filter, and sort, and
// keeps its lanes current from GitHub's public REST API, so every request counts against the
// viewer's own limits: without a token, 10 searches a minute and 60 core requests an hour from
// the viewer's IP. Once a limit pauses updates, the page offers to store the viewer's own
// token in this browser only (localStorage, TOKEN_KEY) and send it to api.github.com, which
// raises those to 30 and 5,000; a token GitHub rejects is dropped and the page goes on
// without one.
//   - Every 30 s, one search query lists the open PRs of all watched repos. Search has its
//     own budget, separate from the core one.
//   - A PR that is new or whose updated_at moved costs 5 core requests: the PR, its reviews,
//     its events (for when reviews were requested), and its head commit's statuses and check
//     runs. CI finishing doesn't move updated_at, so PRs with running CI get their checks
//     re-read every 2 minutes (2 requests).
//   - When a budget runs out, the work waits for its reset and the header says so.
// A refreshed PR goes to the lane build_pages.move would pick, so it can change lanes.
// Rows are rebuilt with textContent only and links must point at github.com, matching the
// build's escaping. The pure functions are exported for tests/test_pages_live.mjs.

const API = "https://api.github.com";
export const POLL_MS = 30_000;
const CI_RECHECK_MS = 120_000;
const TICK_MS = 5_000;
const FULL_COST = 5;
const CI_COST = 2;
const HOUR_MS = 3_600_000;
export const TOKEN_KEY = "jingles-board-token";
// GitHub tokens are word characters (ghp_..., github_pat_...); anything else never reaches a header.
const TOKEN_RE = /^[A-Za-z0-9_]{20,255}$/;
const FAILED = new Set(["failure", "timed_out", "cancelled", "action_required", "startup_failure"]);
const SVG = "http://www.w3.org/2000/svg";

// --- parsing (mirrors build_pages.py) ----------------------------------------------------

export function compile(raw) {
  return {
    ...raw,
    markerRe: new RegExp(`^(?:${raw.marker})$`),
    verdictRe: new RegExp(raw.verdict),
    mine: new Set([raw.owner, ...raw.teams.map((t) => `@${t.split("/").pop()}`)].map(lower)),
    me: new Set([raw.owner, ...raw.teams].map(lower)),
  };
}

function lower(s) {
  return s.toLowerCase();
}

function latest(times) {
  return times.reduce((a, b) => (a === null || b > a ? b : a), null);
}

export function hasMarker(body, markerRe) {
  const text = body.trimEnd();
  return text !== "" && markerRe.test(text.split(/\r\n|\r|\n/).pop().trim());
}

/** The owner's latest submitted review with a marker, or undefined. */
export function markedReview(pr, cfg) {
  const owner = lower(cfg.owner);
  return pr.reviews.filter((r) => lower(r.author) === owner && hasMarker(r.body, cfg.markerRe)).at(-1);
}

/** Each reviewer's latest approval or change request, leaving out bots and the author. */
export function decisions(pr) {
  const out = new Map();
  for (const r of pr.reviews) {
    const human = !r.bot && lower(r.author) !== lower(pr.author);
    if (human && (r.state === "APPROVED" || r.state === "CHANGES_REQUESTED")) out.set(lower(r.author), r);
  }
  return out;
}

/** Change requests still standing: the reviewer hasn't been asked to look again. */
export function changesRequested(pr) {
  const again = new Set(pr.requested.map(lower));
  return [...decisions(pr)].filter(([who, r]) => r.state === "CHANGES_REQUESTED" && !again.has(who)).map(([, r]) => r);
}

/** The latest approval, unless a change request still stands. */
export function approval(pr) {
  if (changesRequested(pr).length) return undefined;
  const approved = [...decisions(pr).values()].filter((r) => r.state === "APPROVED");
  return approved.reduce((a, b) => (!a || b.submitted > a.submitted ? b : a), undefined);
}

/** When my review was asked for (me or a team), if still pending and I haven't reviewed since.
 * GitHub clears my direct request when I review, so a pending one came after my last review
 * even when its event isn't among those loaded. */
export function myRequest(pr, cfg) {
  if (!pr.requested.some((r) => cfg.mine.has(lower(r)))) return null;
  const asked =
    latest(pr.requests.filter(([who]) => cfg.me.has(lower(who))).map(([, when]) => when)) ??
    pr.start ??
    pr.created;
  const owner = lower(cfg.owner);
  const reviewed = latest(pr.reviews.filter((r) => lower(r.author) === owner).map((r) => r.submitted));
  if (reviewed === null || reviewed < asked) return asked;
  return pr.requested.some((r) => lower(r) === owner) ? reviewed : null;
}

/** [chip class, label, detail] from the owner's latest marked review, else why there's none. */
export function verdict(pr, cfg) {
  const marked = markedReview(pr, cfg);
  if (marked) {
    const m = cfg.verdictRe.exec(marked.body);
    if (!m) return ["v-none", "Reviewed", "No verdict line"];
    const [cls, label] = cfg.verdicts[m[1]];
    return [cls, label, (m[2] || "").trim()];
  }
  const none = (detail) => ["v-none", "Not reviewed yet", detail];
  const changes = changesRequested(pr);
  if (changes.length) return none(`Changes requested by ${changes.at(-1).author}`);
  const ok = approval(pr);
  if (ok) return none(`Approved by ${ok.author}`);
  if (!pr.requested.length) return none("No reviewer requested");
  if (lower(pr.author) === lower(cfg.owner)) return none(`Waiting on ${pr.requested.join(", ")}`);
  if (pr.requested.some((r) => lower(r) === lower(cfg.owner))) return none("Requested directly");
  const via = pr.requested.find((r) => cfg.mine.has(lower(r)));
  return none(via ? `Requested via ${via}` : `Not requested from ${cfg.owner}`);
}

/** {lane, since, why, role}: which lane an open PR goes in, as build_pages.move decides. */
export function move(pr, cfg) {
  const mine = lower(pr.author) === lower(cfg.owner);
  const role = mine ? "mine" : "other";
  const opened = pr.start ?? pr.created;
  const marked = markedReview(pr, cfg);
  const m = marked && cfg.verdictRe.exec(marked.body);
  const said = m ? m[1] : null;
  const ci = (cfg.ci[pr.ci ?? ""] ?? ["none"])[0];
  const ciSince = pr.ciStarted ?? opened;
  if (mine) {
    const reasons = changesRequested(pr).map((r) => [r.submitted, "feedback"]);
    if (said === "Continue") reasons.push([marked.submitted, "feedback"]);
    if (ci === "fail") reasons.push([ciSince, "ci-failed"]);
    if (reasons.length) {
      const [since, why] = reasons.reduce((a, b) => (b[0] < a[0] || (b[0] === a[0] && b[1] < a[1]) ? b : a));
      return { lane: "me", since, why, role };
    }
  } else {
    const asked = myRequest(pr, cfg);
    if (asked) return { lane: "me", since: asked, why: "review", role: "review" };
    if (said === "Continue" || said === "Recommend rejecting") {
      return { lane: "them", since: marked.submitted, why: "author", role };
    }
  }
  const ready = said === "Ready to merge" ? marked : said ? undefined : approval(pr);
  if (ready && (ci === "pass" || ci === "none")) return { lane: "ready", since: ready.submitted, why: "ready", role };
  if (ci === "pending") return { lane: "ci", since: ciSince, why: "ci", role };
  if (pr.requested.length) {
    const asked = latest(pr.requests.map(([, when]) => when)) ?? opened;
    return { lane: "them", since: asked > opened ? asked : opened, why: "reviewers", role };
  }
  return { lane: "them", since: opened, why: "author", role };
}

/** A wait clock's duration: minutes under an hour, hours under two days, then days. */
export function fmtWait(h) {
  if (h < 1) return `${Math.floor(h * 60)}m`;
  if (h < 10) return `${(Math.floor(h * 10) / 10).toFixed(1)}h`;
  return h < 48 ? `${Math.floor(h)}h` : `${(Math.floor(h / 2.4) / 10).toFixed(1)}d`;
}

/** Only Your move is colored: ok under half the target, warn under it, late from it. */
export function clockClass(lane, h, target) {
  if (lane !== "me") return "idle";
  return h >= target ? "late" : h >= target / 2 ? "warn" : "ok";
}

export function waitHours(since, now) {
  return Math.max(now - Date.parse(since), 0) / HOUR_MS;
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

/** When CI started on the head commit: its earliest status or check run, or null. */
export function ciStarted(status, runs) {
  const times = [
    ...(status?.statuses ?? []).map((s) => s.created_at),
    ...(runs?.check_runs ?? []).map((r) => r.started_at),
  ].filter(Boolean);
  return times.length ? times.reduce((a, b) => (b < a ? b : a)) : null;
}

/** Row keys are lowercase, since the configured repo names may differ in case from GitHub's. */
export function keyOf(repo, number) {
  return `${lower(repo)}#${number}`;
}

function isBot(user) {
  return user?.type === "Bot" || (user?.login ?? "").endsWith("[bot]");
}

/** A PR from REST: the pull, its reviews and issue events, and its CI rollup and start. */
export function fromRest(repo, pull, reviews, { events = [], ci = null, ciStart = null } = {}) {
  const org = repo.split("/")[0];
  const requests = [];
  const ready = [];
  for (const e of events) {
    if (e.event === "ready_for_review") ready.push(e.created_at);
    if (e.event !== "review_requested") continue;
    if (e.requested_team?.slug) requests.push([`${org}/${e.requested_team.slug}`, e.created_at]);
    else if (e.requested_reviewer?.login) requests.push([e.requested_reviewer.login, e.created_at]);
  }
  const readyAt = ready.length ? ready.reduce((a, b) => (b < a ? b : a)) : null;
  return {
    key: keyOf(repo, pull.number),
    repo: pull.base?.repo?.full_name ?? repo,
    number: pull.number,
    title: pull.title,
    url: pull.html_url,
    author: pull.user?.login ?? "ghost",
    draft: Boolean(pull.draft),
    created: pull.created_at,
    updated: pull.updated_at,
    start: readyAt ?? (pull.draft ? null : pull.created_at),
    sha: pull.head.sha,
    requested: [
      ...(pull.requested_reviewers ?? []).map((u) => u.login),
      ...(pull.requested_teams ?? []).map((t) => `@${t.slug}`),
    ],
    requests: requests.sort((a, b) => (a[1] < b[1] ? -1 : a[1] > b[1] ? 1 : 0)),
    reviews: reviews
      .filter((r) => r.state !== "PENDING" && r.submitted_at)
      .sort((a, b) => (a.submitted_at < b.submitted_at ? -1 : 1))
      .map((r) => ({
        author: r.user?.login ?? "ghost",
        bot: isBot(r.user),
        state: r.state,
        submitted: r.submitted_at,
        body: r.body ?? "",
      })),
    ci,
    ciStarted: ciStart,
  };
}

export function href(url) {
  return typeof url === "string" && url.startsWith("https://github.com/") ? url : "#";
}

/** What a wait clock shows. */
export function clockModel(lane, why, since, cfg, now) {
  const h = waitHours(since, now);
  const cls = clockClass(lane, h, cfg.target);
  return { cls, icon: cls === "late" ? "i-alert" : "i-clock", text: cfg.waits[why].replace("{}", fmtWait(h)) };
}

/** What one row shows; renderRow turns it into elements. */
export function rowModel(pr, cfg, now) {
  const [ciCls, ciLabel] = cfg.ci[pr.ci ?? ""] ?? ["none", "No checks"];
  const mv = move(pr, cfg);
  return {
    key: pr.key,
    repo: lower(pr.repo),
    name: pr.repo.split("/")[1],
    repoHref: href(`https://github.com/${pr.repo}`),
    number: pr.number,
    title: pr.title,
    href: href(pr.url),
    draft: pr.draft,
    author: pr.author,
    ...mv,
    clock: clockModel(mv.lane, mv.why, mv.since, cfg, now),
    ci: [ciCls, `CI ${lower(ciLabel)}`],
    verdict: verdict(pr, cfg),
    text: lower(`${pr.title} #${pr.number} ${pr.author} ${pr.repo}`),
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

// --- the viewer's token ------------------------------------------------------------------

/** A pasted token, trimmed, if it looks like a GitHub token; else null. */
export function cleanToken(raw) {
  const token = String(raw ?? "").trim();
  return TOKEN_RE.test(token) ? token : null;
}

/** The token saved in storage, or null (none, malformed, or storage blocked). */
export function loadToken(storage) {
  try {
    return cleanToken(storage?.getItem(TOKEN_KEY));
  } catch {
    return null;
  }
}

/** Save a token, or remove it with null; false if storage is blocked. */
export function saveToken(storage, token) {
  try {
    if (token) storage.setItem(TOKEN_KEY, token);
    else storage.removeItem(TOKEN_KEY);
    return true;
  } catch {
    return false;
  }
}

/** Request headers for api.github.com, with the viewer's token when there is one. */
export function requestHeaders(token) {
  const headers = { Accept: "application/vnd.github+json" };
  if (token) headers.Authorization = `Bearer ${token}`;
  return headers;
}

/** Fresh search and core budgets: GitHub's limits with and without a token. */
export function budgets(token) {
  return token ? { search: new Budget(30), core: new Budget(5000) } : { search: new Budget(10), core: new Budget(60) };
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

// --- the toolbar (client-side only) ------------------------------------------------------

/** Whether a row (its dataset) passes the search and repo filter, and the role filter. */
export function matches(row, view, { role = true } = {}) {
  if (view.q && !row.text.includes(lower(view.q.trim()))) return false;
  if (view.repo !== "all" && row.repo !== view.repo) return false;
  return !role || view.role === "all" || row.role === view.role;
}

function cmp(a, b) {
  return a < b ? -1 : a > b ? 1 : 0;
}

/** Row orders within a lane, over row datasets; ISO times compare as strings. */
export const SORTS = {
  clock: (a, b) => cmp(a.since, b.since) || cmp(a.created, b.created),
  age: (a, b) => cmp(a.created, b.created),
  updated: (a, b) => cmp(b.updated, a.updated),
  repo: (a, b) => cmp(a.repo, b.repo) || Number(b.number) - Number(a.number),
};

/** Show, hide, sort, and count rows for the current view. */
export function applyView(doc, view) {
  const rows = [...doc.querySelectorAll(".s-row[data-pr]")];
  const counts = { all: 0, review: 0, mine: 0, other: 0 };
  for (const row of rows) {
    if (!matches(row.dataset, view, { role: false })) continue;
    counts.all += 1;
    counts[row.dataset.role] += 1;
  }
  for (const btn of doc.querySelectorAll(".seg [data-role]")) {
    btn.setAttribute("aria-pressed", String(btn.dataset.role === view.role));
    btn.querySelector(".n").textContent = counts[btn.dataset.role];
  }
  for (const lane of doc.querySelectorAll(".d-lane[data-lane]")) {
    const list = lane.querySelector(".list");
    const mine = [...list.querySelectorAll(".s-row[data-pr]")];
    const order = [...mine].sort((a, b) => SORTS[view.sort](a.dataset, b.dataset));
    if (order.some((row, i) => row !== mine[i])) {
      const empty = list.querySelector(".d-empty");
      for (const row of order) list.insertBefore(row, empty);
    }
    let shown = 0;
    for (const row of mine) {
      row.hidden = !matches(row.dataset, view);
      if (!row.hidden) shown += 1;
    }
    lane.querySelector("h2 .count").textContent = shown;
    const empty = list.querySelector(".d-empty");
    if (empty) empty.hidden = mine.length > 0;
    lane.hidden = !shown && !empty;
  }
  const chip = doc.getElementById("clear-repo");
  if (chip) {
    chip.hidden = view.repo === "all";
    const option = doc.querySelector(`#repo option[value="${CSS.escape(view.repo)}"]`);
    chip.replaceChildren(icon(doc, "i-repo"), option?.textContent ?? view.repo, " ", icon(doc, "i-x"));
    chip.setAttribute("aria-label", `Show all repos, not only ${option?.textContent ?? view.repo}`);
  }
  const select = doc.getElementById("repo");
  if (select) {
    select.value = view.repo;
    pickers.get(select)?.();
  }
}

// --- dropdowns ---------------------------------------------------------------------------
// Each toolbar <select> gets a button and a menu drawn like the rest of the page, since a native
// select's list can't be styled. The select stays in the page, hidden, as the source of truth:
// picking an option sets its value and fires "change", so everything else reads only the
// select, and without this script the native one still works. pickers maps a select to its
// menu's sync, for code that sets the select's value directly.
const pickers = new WeakMap();

function enhanceSelect(doc, select) {
  const wrap = select.parentElement;
  const label = select.getAttribute("aria-label");
  const btn = el(doc, "button", "sel-btn");
  btn.type = "button";
  btn.setAttribute("aria-haspopup", "listbox");
  btn.setAttribute("aria-expanded", "false");
  const text = el(doc, "span");
  btn.append(text, icon(doc, "i-chev"));
  const menu = el(doc, "ul", "sel-menu");
  menu.id = `${select.id}-menu`;
  menu.setAttribute("role", "listbox");
  menu.setAttribute("aria-label", label);
  menu.tabIndex = -1;
  menu.hidden = true;
  btn.setAttribute("aria-controls", menu.id);
  const items = [...select.options].map((option, i) => {
    const li = el(doc, "li", "sel-opt", option.textContent);
    li.id = `${menu.id}-${i}`;
    li.setAttribute("role", "option");
    return li;
  });
  menu.append(...items);
  select.hidden = true;
  select.tabIndex = -1;
  wrap.append(btn, menu);

  let active = 0;
  const sync = () => {
    const chosen = Math.max(select.selectedIndex, 0);
    text.textContent = select.options[chosen]?.textContent ?? "";
    btn.setAttribute("aria-label", `${label}: ${text.textContent}`);
    items.forEach((li, i) => li.setAttribute("aria-selected", String(i === chosen)));
  };
  const highlight = (i) => {
    active = (i + items.length) % items.length;
    items.forEach((li, n) => li.classList.toggle("active", n === active));
    menu.setAttribute("aria-activedescendant", items[active].id);
    items[active].scrollIntoView?.({ block: "nearest" });
  };
  const open = () => {
    menu.hidden = false;
    btn.setAttribute("aria-expanded", "true");
    highlight(Math.max(select.selectedIndex, 0));
    menu.focus();
  };
  const close = (refocus) => {
    if (menu.hidden) return;
    menu.hidden = true;
    btn.setAttribute("aria-expanded", "false");
    if (refocus) btn.focus();
  };
  const pick = (i) => {
    if (select.selectedIndex !== i) {
      select.selectedIndex = i;
      select.dispatchEvent(new Event("change", { bubbles: true }));
    }
    sync();
    close(true);
  };
  const keys = {
    ArrowDown: () => highlight(active + 1),
    ArrowUp: () => highlight(active - 1),
    Home: () => highlight(0),
    End: () => highlight(items.length - 1),
    Enter: () => pick(active),
    " ": () => pick(active),
    Escape: () => close(true),
  };
  // Safari and Firefox on macOS don't focus a clicked button, so without this the mousedown
  // would blur the open menu (closing it) and the click would open it again.
  btn.addEventListener("mousedown", (e) => e.preventDefault());
  btn.addEventListener("click", () => (menu.hidden ? open() : close(true)));
  btn.addEventListener("keydown", (e) => {
    if (e.key !== "ArrowDown" && e.key !== "ArrowUp") return;
    e.preventDefault();
    open();
  });
  menu.addEventListener("keydown", (e) => {
    if (!keys[e.key]) return;
    e.preventDefault();
    keys[e.key]();
  });
  menu.addEventListener("click", (e) => {
    const li = e.target.closest(".sel-opt");
    if (li) pick(items.indexOf(li));
  });
  menu.addEventListener("mousemove", (e) => {
    const li = e.target.closest(".sel-opt");
    if (li && !li.classList.contains("active")) highlight(items.indexOf(li));
  });
  menu.addEventListener("focusout", (e) => {
    if (!wrap.contains(e.relatedTarget)) close(false);
  });
  doc.addEventListener("click", (e) => {
    if (!wrap.contains(e.target)) close(false);
  });
  pickers.set(select, sync);
  sync();
}

function setupView(doc) {
  const view = { q: "", role: "all", repo: "all", sort: "repo" };
  const bar = doc.getElementById("toolbar");
  if (!bar) return view;
  const redraw = () => applyView(doc, view);
  for (const id of ["repo", "sort"]) enhanceSelect(doc, doc.getElementById(id));
  doc.getElementById("q").addEventListener("input", (e) => {
    view.q = e.target.value;
    redraw();
  });
  doc.getElementById("repo").addEventListener("change", (e) => {
    view.repo = e.target.value;
    redraw();
  });
  doc.getElementById("sort").addEventListener("change", (e) => {
    view.sort = e.target.value;
    redraw();
  });
  doc.getElementById("clear-repo").addEventListener("click", () => {
    view.repo = "all";
    redraw();
  });
  bar.querySelector(".seg").addEventListener("click", (e) => {
    const btn = e.target.closest("[data-role]");
    if (!btn) return;
    view.role = btn.dataset.role;
    redraw();
  });
  doc.addEventListener("click", (e) => {
    const btn = e.target.closest(".repo-btn[data-repo-filter]");
    if (!btn) return;
    view.repo = btn.dataset.repoFilter;
    redraw();
  });
  // A reload can restore form fields; start from what they show.
  view.q = doc.getElementById("q").value;
  view.sort = doc.getElementById("sort").value;
  view.repo = doc.getElementById("repo").value;
  redraw();
  return view;
}

// --- rendering ---------------------------------------------------------------------------

function el(doc, tag, cls, text) {
  const node = doc.createElement(tag);
  if (cls) node.className = cls;
  if (text !== undefined) node.textContent = text;
  return node;
}

function icon(doc, name, cls = "i sm") {
  const svg = doc.createElementNS(SVG, "svg");
  svg.setAttribute("class", cls);
  svg.setAttribute("aria-hidden", "true");
  const use = doc.createElementNS(SVG, "use");
  use.setAttribute("href", `#${name}`);
  svg.append(use);
  return svg;
}

/** Every PR and repo link opens in a new tab, without handing GitHub this page. */
function link(doc, url, cls) {
  const a = el(doc, "a", cls);
  a.href = url;
  a.target = "_blank";
  a.rel = "noopener noreferrer";
  return a;
}

/** The same markup as build_pages._row. */
export function renderRow(doc, m, pr, cfg) {
  const edge = { mine: " r-mine", review: " r-review" }[m.role] ?? "";
  const row = el(doc, "div", `s-row${edge}${m.draft ? " is-draft" : ""}`);
  Object.assign(row.dataset, {
    pr: m.key,
    repo: m.repo,
    number: String(m.number),
    created: pr.created,
    updated: pr.updated,
    since: m.since,
    lane: m.lane,
    why: m.why,
    role: m.role,
    text: m.text,
  });

  const title = link(doc, m.href, "prlink");
  title.title = "Opens in a new tab";
  title.append(m.title);
  if (m.draft) title.append(" ", el(doc, "span", "sr-only", "(Draft)")); // shown by its gray title
  title.append(icon(doc, "i-ext"));
  const ci = el(doc, "span", `ci ${m.ci[0]}`);
  Object.assign(ci, { title: m.ci[1] });
  ci.setAttribute("role", "img");
  ci.setAttribute("aria-label", m.ci[1]);
  ci.append(icon(doc, cfg.icons[m.ci[0]]));
  const filter = el(doc, "button", "repo-btn");
  filter.type = "button";
  filter.dataset.repoFilter = m.repo;
  filter.title = `Show only ${m.name}`;
  filter.append(icon(doc, "i-repo"), m.name);
  const ext = link(doc, m.repoHref, "repo-ext");
  ext.title = `Open ${m.name} on GitHub`;
  ext.setAttribute("aria-label", `Open ${m.name} on GitHub`);
  ext.append(icon(doc, "i-ext"));
  const repo = el(doc, "span", "b-repo");
  repo.append(filter, ext);
  const meta = el(doc, "div", "s-meta");
  meta.append(ci, el(doc, "span", "num", `#${m.number}`), repo);
  if (m.role === "mine") {
    const you = el(doc, "span", "you-tag");
    you.append(icon(doc, "i-user"), "You");
    meta.append(you);
  } else {
    meta.append(el(doc, "span", "who", m.author));
  }
  const t = el(doc, "div", "t");
  t.append(title, meta);

  const wait = el(doc, "div", "wait");
  const clock = el(doc, "span", `clock ${m.clock.cls}`);
  clock.append(icon(doc, m.clock.icon), m.clock.text);
  wait.append(clock);

  const [vCls, vLabel, vDetail] = m.verdict;
  const said = el(doc, "div", "s-v");
  if (vCls === "v-none") {
    said.append(el(doc, "span", "reason", vDetail || vLabel));
  } else {
    const chip = el(doc, "span", `chip ${vCls}`);
    chip.append(icon(doc, cfg.icons[vCls]), vLabel);
    said.append(chip);
    if (vDetail) said.append(el(doc, "small", "", vDetail));
  }
  row.append(t, wait, said);
  return row;
}

/** Bring a row's wait clock up to now. */
function tickClock(row, cfg, now) {
  const { lane, why, since } = row.dataset;
  const m = clockModel(lane, why, since, cfg, now);
  const clock = row.querySelector(".clock");
  clock.className = `clock ${m.cls}`;
  clock.querySelector("use").setAttribute("href", `#${m.icon}`);
  clock.lastChild.textContent = m.text;
}

// --- the page ----------------------------------------------------------------------------

class RateLimited extends Error {}
class TokenRejected extends Error {
  constructor(token) {
    super("token rejected");
    this.token = token;
  }
}

async function get(url, budget, token) {
  // no-cache revalidates instead of reusing GitHub's 60 s cached responses.
  const res = await fetch(url, { headers: requestHeaders(token), cache: "no-cache" });
  if (res.status === 401 && token) throw new TokenRejected(token);
  budget.update(res.headers);
  if ((res.status === 403 || res.status === 429) && budget.remaining === 0) throw new RateLimited();
  if (!res.ok) throw new Error(`${res.status} from ${url}`);
  return res.json();
}

function agoText(ms) {
  const s = Math.round(ms / 1000);
  if (s < 5) return "just now";
  return s < 60 ? `${s}s ago` : `${Math.floor(s / 60)}m ago`;
}

function clockTime(ms) {
  return new Date(ms).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
}

function start(doc) {
  const view = setupView(doc);
  const cfgNode = doc.getElementById("board-config");
  const pill = doc.getElementById("live");
  if (!cfgNode || !pill) return;
  const cfg = compile(JSON.parse(cfgNode.textContent));
  const tick = () => {
    const now = Date.now();
    for (const row of doc.querySelectorAll(".s-row[data-pr]")) tickClock(row, cfg, now);
  };
  setInterval(tick, TICK_MS);
  if (typeof fetch !== "function") return;

  const watched = new Set(cfg.repos.map(lower));
  const url = searchUrl(cfg.repos);
  const storage = (() => {
    try {
      return globalThis.localStorage ?? null;
    } catch {
      return null; // blocked site data
    }
  })();
  let token = loadToken(storage);
  let tokenRejected = false;
  let { search, core } = budgets(token);
  const known = new Map(); // key -> updated_at on screen
  const models = new Map(); // key -> PR, for rows fetched live
  const ciChecked = new Map(); // key -> ms
  const queue = new Map(); // key -> "full" | "ci"
  const snapshotMs = Date.parse(cfg.snapshot);
  let lastPoll = 0;
  let failing = false;
  let timer = 0;
  let running = false;

  for (const row of doc.querySelectorAll(".s-row[data-pr]")) known.set(row.dataset.pr, row.dataset.updated);

  const rowOf = (key) => doc.querySelector(`.s-row[data-pr="${CSS.escape(key)}"]`);

  function place(pr) {
    if (!watched.has(lower(pr.repo))) return;
    const m = rowModel(pr, cfg, Date.now());
    const list = doc.querySelector(`.d-lane[data-lane="${m.lane}"] .list`);
    if (!list) return;
    const row = renderRow(doc, m, pr, cfg);
    rowOf(pr.key)?.remove();
    list.insertBefore(row, list.querySelector(".d-empty"));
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
    const pull = await get(`${base}/pulls/${number}`, core, token);
    if (pull.state !== "open") return drop(key);
    const sha = pull.head.sha;
    const [reviews, events, status, runs] = await Promise.all([
      get(`${base}/pulls/${number}/reviews?per_page=100`, core, token),
      get(`${base}/issues/${number}/events?per_page=100`, core, token),
      get(`${base}/commits/${sha}/status`, core, token),
      get(`${base}/commits/${sha}/check-runs?per_page=100`, core, token),
    ]);
    const ci = ciRollup(status, runs);
    place(fromRest(repo, pull, reviews, { events, ci, ciStart: ciStarted(status, runs) }));
  }

  async function recheckCi(key) {
    const pr = models.get(key);
    if (!pr) return refresh(key); // a snapshot row: no head sha yet
    const base = `${API}/repos/${pr.repo}/commits/${pr.sha}`;
    const [status, runs] = await Promise.all([
      get(`${base}/status`, core, token),
      get(`${base}/check-runs?per_page=100`, core, token),
    ]);
    const ci = ciRollup(status, runs);
    if (ci === pr.ci) ciChecked.set(key, Date.now());
    else place({ ...pr, ci, ciStarted: ciStarted(status, runs) });
  }

  function queueCiRechecks(now) {
    for (const row of doc.querySelectorAll(".s-row[data-pr]")) {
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
    if (token) text += " · your token";
    else if (tokenRejected) text += " · token rejected, removed";
    if (doc.hidden) {
      state = "paused";
      text = "Live updates paused while this tab is hidden";
    } else if (failing) {
      state = "error";
      text = "Live updates unavailable, retrying";
    } else if (!search.canSpend(1, now)) {
      state = "waiting";
      text = `Live updates resume at ${clockTime(search.reset)}`;
    } else if (queue.size && !core.canSpend(CI_COST, now)) {
      state = "waiting";
      text = `Live · ${queue.size} waiting for GitHub's rate limit until ${clockTime(core.reset)}`;
    }
    pill.dataset.state = state;
    pill.querySelector(".live-text").textContent = text;
    pill.hidden = false;
    // A token is offered only once GitHub's free limit has paused updates, or after GitHub
    // rejected one, where the reason is in view; with one saved, the button removes it.
    if (toggle && form) toggle.hidden = !(token || tokenRejected || state === "waiting" || !form.hidden);
  }

  async function poll() {
    clearTimeout(timer);
    if (running || doc.hidden) return show();
    running = true;
    try {
      if (search.canSpend(1, Date.now())) {
        const { changed, removed } = diffSearch(known, await get(url, search, token));
        removed.forEach(drop);
        for (const key of changed) queue.set(key, "full");
        lastPoll = Date.now();
      }
      queueCiRechecks(Date.now());
      await drain();
      failing = false;
    } catch (err) {
      if (err instanceof TokenRejected) {
        // A poll started with an older token must not remove one saved since.
        if (err.token === token) {
          setToken(null);
          tokenRejected = true;
        }
      } else {
        failing = !(err instanceof RateLimited);
      }
    } finally {
      running = false;
      applyView(doc, view);
      show();
      timer = setTimeout(poll, POLL_MS);
    }
  }

  // The token button opens a one-field form; with a token saved it removes it.
  const toggle = doc.getElementById("token-toggle");
  const form = doc.getElementById("token-form");
  const input = doc.getElementById("token-input");

  function setToken(next) {
    token = next;
    saveToken(storage, next);
    ({ search, core } = budgets(next));
    if (toggle) {
      toggle.textContent = next ? "Remove my token" : "Keep it live with a GitHub token";
      toggle.setAttribute("aria-expanded", "false");
    }
    if (form) form.hidden = true;
  }

  if (toggle && form && input) {
    setToken(token);
    toggle.addEventListener("click", () => {
      if (token) {
        setToken(null);
        return show();
      }
      form.hidden = !form.hidden;
      toggle.setAttribute("aria-expanded", String(!form.hidden));
      if (!form.hidden) input.focus();
    });
    input.addEventListener("input", () => input.setCustomValidity(""));
    form.addEventListener("submit", (e) => {
      e.preventDefault();
      const next = cleanToken(input.value);
      input.setCustomValidity(""); // the form is novalidate: this handler does the checking
      if (!next) {
        input.setCustomValidity("That doesn't look like a GitHub token");
        input.reportValidity();
        return;
      }
      input.value = "";
      tokenRejected = false;
      setToken(next);
      poll();
    });
  }

  doc.addEventListener("visibilitychange", () => {
    const wait = POLL_MS - (Date.now() - lastPoll);
    if (doc.hidden || running) return show();
    if (wait <= 0) return poll();
    clearTimeout(timer);
    timer = setTimeout(poll, wait);
    show();
  });
  setInterval(show, TICK_MS);
  poll();
}

if (typeof document !== "undefined") start(document);
