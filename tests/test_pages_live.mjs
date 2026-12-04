// scripts/pages_live.mjs, the board's live layer: its parsing and lanes must agree with
// build_pages.py. Run with `make test-js` (node --test). The config mirrors what
// build_pages._config embeds; tests/test_build_pages.py checks the embedded copy against the
// Python patterns.

import assert from "node:assert/strict";
import { test } from "node:test";

import {
  Budget,
  budgets,
  ciRollup,
  cleanToken,
  ciStarted,
  clockClass,
  compile,
  diffSearch,
  fmtWait,
  fromRest,
  hasMarker,
  href,
  loadToken,
  matches,
  move,
  renderRow,
  requestHeaders,
  rowModel,
  saveToken,
  searchUrl,
  SORTS,
  TOKEN_KEY,
  verdict,
} from "../scripts/pages_live.mjs";

const RAW = {
  owner: "jgchn",
  teams: ["inference-sim/maintainers"],
  repos: ["inference-sim/inference-sim"],
  snapshot: "2026-12-02T13:00:00Z",
  marker: String.raw`<!-- pr-reviewer sha=\S+ draft=\d+ -->`,
  verdict: String.raw`\*\*Verdict:\*\*\s*(Continue|Ready to merge|Recommend rejecting)\b\s*(?:\((.*)\))?`,
  verdicts: {
    "Ready to merge": ["v-ready", "Ready to merge"],
    Continue: ["v-cont", "Changes needed"],
    "Recommend rejecting": ["v-reject", "Recommend rejecting"],
  },
  ci: {
    SUCCESS: ["pass", "Passing"],
    FAILURE: ["fail", "Failing"],
    ERROR: ["fail", "Failing"],
    PENDING: ["pending", "Running"],
    EXPECTED: ["pending", "Running"],
  },
  target: 24,
  icons: {
    pass: "i-check",
    fail: "i-x",
    pending: "i-pending",
    none: "i-pending",
    "v-ready": "i-check",
    "v-cont": "i-chat",
    "v-reject": "i-x",
  },
  waits: {
    review: "{} waiting on you",
    feedback: "{} since feedback",
    "ci-failed": "{} with failing CI",
    author: "{} with author",
    reviewers: "{} awaiting review",
    ci: "{} with CI",
    ready: "ready {}",
  },
};
const cfg = compile(RAW);
const MARKER = "<!-- pr-reviewer sha=abc123 draft=7 -->";
const NOW = Date.parse("2026-12-02T13:00:00Z");
const REPO = "inference-sim/inference-sim";

function review(author, body, submitted, state = "COMMENTED") {
  return { user: { login: author }, body, state, submitted_at: submitted };
}

function pull(overrides = {}) {
  return {
    number: 101,
    title: "Add <prefix> cache & routing",
    html_url: "https://github.com/inference-sim/inference-sim/pull/101",
    state: "open",
    draft: false,
    created_at: "2026-11-20T09:00:00Z",
    updated_at: "2026-11-30T09:00:00Z",
    user: { login: "alice" },
    head: { sha: "deadbeef" },
    requested_reviewers: [{ login: "JGCHN" }],
    requested_teams: [{ slug: "maintainers" }],
    ...overrides,
  };
}

test("the marker must be the body's last line", () => {
  assert.ok(hasMarker(`Looks good.\n\n${MARKER}\n  `, cfg.markerRe));
  assert.ok(!hasMarker(`${MARKER}\nand then more`, cfg.markerRe));
  assert.ok(!hasMarker(`x ${MARKER}`, cfg.markerRe));
  assert.ok(!hasMarker("", cfg.markerRe));
});

test("the verdict comes from the owner's latest marked review", () => {
  const reviews = [
    review("jgchn", `**Verdict:** Ready to merge\n${MARKER}`, "2026-11-21T10:00:00Z"),
    review("mallory", `**Verdict:** Recommend rejecting\n${MARKER}`, "2026-11-23T10:00:00Z"),
    review("jgchn", "**Verdict:** Continue (2 blocking)\nno marker", "2026-11-24T10:00:00Z"),
    review("JGChn", `**Verdict:** Continue (2 blocking, 1 should fix)\n${MARKER}`, "2026-11-22T10:00:00Z"),
    review("jgchn", `**Verdict:** Ready to merge\n${MARKER}`, "2026-11-25T10:00:00Z", "PENDING"),
  ];
  const pr = fromRest(REPO, pull(), reviews);
  assert.deepEqual(verdict(pr, cfg), ["v-cont", "Changes needed", "2 blocking, 1 should fix"]);
  pr.reviews = [{ author: "jgchn", body: `No verdict here\n${MARKER}` }];
  assert.deepEqual(verdict(pr, cfg), ["v-none", "Reviewed", "No verdict line"]);
});

test("without a marked review, the detail says why", () => {
  const base = fromRest(REPO, pull(), []);
  const detail = (pr) => verdict(pr, cfg)[2];
  assert.deepEqual(verdict(base, cfg), ["v-none", "Not reviewed yet", "Requested directly"]);
  assert.equal(detail({ ...base, requested: [] }), "No reviewer requested");
  assert.equal(detail({ ...base, requested: ["carol"] }), "Not requested from jgchn");
  assert.equal(detail({ ...base, requested: ["@maintainers"] }), "Requested via @maintainers");
  assert.equal(detail({ ...base, author: "jgchn", requested: ["carol", "dave"] }), "Waiting on carol, dave");
  const approved = [review("bob", "", "2026-11-21T10:00:00Z", "APPROVED")];
  assert.equal(detail(fromRest(REPO, pull(), approved)), "Approved by bob");
  const changes = [review("bob", "", "2026-11-21T10:00:00Z", "CHANGES_REQUESTED")];
  assert.equal(detail(fromRest(REPO, pull(), changes)), "Changes requested by bob");
});

// --- lanes (the same cases as test_build_pages.py) ---------------------------------------

const T0 = "2026-12-01T09:00:00Z";
const at = (h) => new Date(Date.parse(T0) + h * 3_600_000).toISOString().replace(".000Z", "Z");
const said = (v) => `**Verdict:** ${v} (details)\n\n${MARKER}`;

function pr(overrides = {}) {
  return {
    key: `${REPO}#7`,
    repo: REPO,
    number: 7,
    title: "Tune the scheduler",
    url: `https://github.com/${REPO}/pull/7`,
    author: "alice",
    draft: false,
    created: T0,
    updated: T0,
    start: T0,
    requested: [],
    requests: [],
    reviews: [],
    ci: "SUCCESS",
    ciStarted: null,
    ...overrides,
  };
}

function rv(author, hours, body = "", state = "COMMENTED") {
  return { author, bot: false, state, submitted: at(hours), body };
}

const lane = (lane, since, why, role) => ({ lane, since, why, role });

test("a team review request is my move", () => {
  const p = pr({ requested: ["@maintainers"], requests: [["inference-sim/maintainers", at(2)]] });
  assert.deepEqual(move(p, cfg), lane("me", at(2), "review", "review"));
  assert.equal(move(p, compile({ ...RAW, teams: [] })).lane, "them"); // not my team
  const reviewed = { ...p, reviews: [rv("jgchn", 3)] };
  assert.equal(move(reviewed, cfg).lane, "them"); // I reviewed since
  const again = { ...reviewed, requested: ["jgchn"], requests: [...p.requests, ["jgchn", at(5)]] };
  assert.deepEqual(move(again, cfg), lane("me", at(5), "review", "review"));
  const unseen = { ...reviewed, requested: ["jgchn"] }; // the re-request's event wasn't loaded
  assert.deepEqual(move(unseen, cfg), lane("me", at(3), "review", "review"));
});

test("my PR with a Continue verdict is my move", () => {
  const p = pr({ author: "jgchn", requested: ["bob"], reviews: [rv("jgchn", 3, said("Continue"))] });
  assert.deepEqual(move(p, cfg), lane("me", at(3), "feedback", "mine"));
  const failing = { ...p, ci: "FAILURE", ciStarted: at(1) };
  assert.deepEqual(move(failing, cfg), lane("me", at(1), "ci-failed", "mine"));
  const asked = pr({ author: "jgchn", reviews: [rv("bob", 4, "", "CHANGES_REQUESTED")] });
  assert.deepEqual(move(asked, cfg), lane("me", at(4), "feedback", "mine"));
  const again = { ...asked, requested: ["bob"], requests: [["bob", at(6)]] };
  assert.deepEqual(move(again, cfg), lane("them", at(6), "reviewers", "mine"));
});

test("my Changes needed verdict on their PR is their move", () => {
  const p = pr({ reviews: [rv("jgchn", 5, said("Continue"))] });
  assert.deepEqual(move(p, cfg), lane("them", at(5), "author", "other"));
  const rejected = pr({ reviews: [rv("jgchn", 6, said("Recommend rejecting"))], ci: "PENDING" });
  assert.deepEqual(move(rejected, cfg), lane("them", at(6), "author", "other"));
});

test("running CI without a verdict is waiting on CI", () => {
  const p = pr({ ci: "PENDING", ciStarted: at(1), requested: ["carol"] });
  assert.deepEqual(move(p, cfg), lane("ci", at(1), "ci", "other"));
  assert.equal(move({ ...p, ciStarted: null }, cfg).since, T0); // opened
});

test("a Ready to merge verdict is ready to merge", () => {
  const p = pr({ reviews: [rv("jgchn", 4, said("Ready to merge"))] });
  assert.deepEqual(move(p, cfg), lane("ready", at(4), "ready", "other"));
  assert.equal(move({ ...p, ci: null }, cfg).lane, "ready"); // no checks
  assert.equal(move({ ...p, ci: "PENDING", ciStarted: at(5) }, cfg).lane, "ci");
  const approved = pr({ author: "jgchn", reviews: [rv("bob", 7, "", "APPROVED")] });
  assert.deepEqual(move(approved, cfg), lane("ready", at(7), "ready", "mine"));
});

test("PRs waiting on reviewers are their move", () => {
  const requests = [
    ["bob", at(2)],
    ["carol", at(8)],
  ];
  const mine = pr({ author: "jgchn", requested: ["bob", "carol"], requests });
  assert.deepEqual(move(mine, cfg), lane("them", at(8), "reviewers", "mine"));
  const drafted = { ...mine, start: at(10), requests: [["bob", at(2)]] };
  assert.equal(move(drafted, cfg).since, at(10)); // asked while still a draft
  assert.deepEqual(move(pr(), cfg), lane("them", T0, "author", "other"));
  const nobody = { ...mine, requested: [] };
  assert.deepEqual(move(nobody, cfg), lane("them", T0, "author", "mine"));
});

test("wait clocks match the build", () => {
  assert.deepEqual([0.5, 7.56, 26.9, 47.9, 70].map(fmtWait), ["30m", "7.5h", "26h", "47h", "2.9d"]);
  const classes = [11.9, 12, 23.9, 24].map((h) => clockClass("me", h, 24));
  assert.deepEqual(classes, ["ok", "warn", "warn", "late"]);
  assert.equal(clockClass("them", 100, 24), "idle");
});

test("issue events give review requests and the ready time", () => {
  const events = [
    { event: "review_requested", created_at: "2026-11-21T00:00:00Z", requested_team: { slug: "maintainers" } },
    { event: "review_requested", created_at: "2026-11-20T10:00:00Z", requested_reviewer: { login: "JGCHN" } },
    { event: "ready_for_review", created_at: "2026-11-20T12:00:00Z" },
    { event: "labeled", created_at: "2026-11-20T13:00:00Z" },
  ];
  const p = fromRest(REPO, pull(), [], { events, ci: "PENDING", ciStart: at(1) });
  assert.deepEqual(p.requests, [
    ["JGCHN", "2026-11-20T10:00:00Z"],
    ["inference-sim/maintainers", "2026-11-21T00:00:00Z"],
  ]);
  assert.equal(p.start, "2026-11-20T12:00:00Z");
  assert.deepEqual([p.ci, p.ciStarted], ["PENDING", at(1)]);
  assert.equal(fromRest(REPO, pull({ draft: true }), []).start, null);
  const cased = pull({ base: { repo: { full_name: "Inference-Sim/Inference-Sim" } } });
  assert.equal(fromRest(REPO, cased, []).repo, "Inference-Sim/Inference-Sim");
});

test("CI rolls statuses and check runs up like GraphQL", () => {
  const ok = { status: "completed", conclusion: "success" };
  assert.equal(ciRollup({ statuses: [] }, { check_runs: [] }), null);
  assert.equal(ciRollup({ statuses: [{ state: "success" }] }, { check_runs: [ok] }), "SUCCESS");
  assert.equal(ciRollup(null, { check_runs: [ok, { status: "completed", conclusion: "skipped" }] }), "SUCCESS");
  assert.equal(ciRollup(null, { check_runs: [ok, { status: "in_progress", conclusion: null }] }), "PENDING");
  assert.equal(ciRollup({ statuses: [{ state: "pending" }] }, null), "PENDING");
  assert.equal(ciRollup({ statuses: [{ state: "error" }] }, { check_runs: [ok] }), "FAILURE");
  const cancelled = { status: "completed", conclusion: "cancelled" };
  assert.equal(ciRollup(null, { check_runs: [cancelled, { status: "queued" }] }), "FAILURE");
});

test("CI started at its earliest status or check run", () => {
  const runs = { check_runs: [{ started_at: "2026-12-01T10:00:00Z" }, { started_at: null }] };
  const status = { statuses: [{ created_at: "2026-12-01T11:00:00Z" }] };
  assert.equal(ciStarted(status, runs), "2026-12-01T10:00:00Z");
  assert.equal(ciStarted({ statuses: [] }, null), null);
});

test("a row shows whose move it is and for how long", () => {
  const p = fromRest("Inference-Sim/inference-sim", pull({ draft: true }), [], { ci: "PENDING" });
  const m = rowModel(p, cfg, NOW);
  assert.equal(m.key, "inference-sim/inference-sim#101");
  assert.equal(m.title, "Add <prefix> cache & routing"); // set as textContent, never as HTML
  assert.deepEqual([m.lane, m.why, m.role, m.since], ["me", "review", "review", "2026-11-20T09:00:00Z"]);
  assert.deepEqual(m.clock, { cls: "late", icon: "i-alert", text: "12.1d waiting on you" });
  assert.deepEqual(m.ci, ["pending", "CI running"]);
  assert.equal(m.repo, "inference-sim/inference-sim");
  assert.equal(m.text, "add <prefix> cache & routing #101 alice inference-sim/inference-sim");
  assert.deepEqual(rowModel({ ...p, ci: null }, cfg, NOW).ci, ["none", "CI no checks"]);
});

test("links stay on GitHub", () => {
  assert.equal(href("https://github.com/a/b/pull/1"), "https://github.com/a/b/pull/1");
  assert.equal(href("javascript:alert(1)"), "#");
  assert.equal(href("https://github.com.evil.example/x"), "#");
});

test("the toolbar filters by search, repo, and role", () => {
  const row = { text: `tune the scheduler #7 alice ${REPO}`, repo: REPO, role: "review" };
  const view = { q: "", repo: "all", role: "all" };
  assert.ok(matches(row, view));
  assert.ok(matches(row, { ...view, q: " #7 " }) && matches(row, { ...view, q: "ALICE" }));
  assert.ok(!matches(row, { ...view, q: "bob" }));
  assert.ok(!matches(row, { ...view, repo: "inference-sim/accuracy-dashboard" }));
  assert.ok(matches(row, { ...view, role: "review" }) && !matches(row, { ...view, role: "mine" }));
  assert.ok(matches(row, { ...view, role: "mine" }, { role: false })); // counts ignore the role
});

test("the toolbar sorts within a lane", () => {
  const rows = [
    { pr: "a", since: "2026-12-01", created: "2026-11-01", updated: "2026-12-01", repo: "b/x", number: "1" },
    { pr: "b", since: "2026-11-30", created: "2026-11-05", updated: "2026-12-02", repo: "a/x", number: "2" },
    { pr: "c", since: "2026-12-02", created: "2026-10-01", updated: "2026-11-01", repo: "a/x", number: "9" },
  ];
  const order = (k) => [...rows].sort(SORTS[k]).map((r) => r.pr).join("");
  assert.deepEqual(["clock", "age", "updated", "repo"].map(order), ["bac", "cab", "bac", "cba"]);
});

// Just enough DOM for renderRow.
class Node {
  constructor(tag) {
    Object.assign(this, { tag, children: [], attrs: {}, dataset: {}, className: "" });
  }
  setAttribute(k, v) {
    this.attrs[k] = v;
  }
  append(...kids) {
    this.children.push(...kids);
  }
  set textContent(t) {
    this.children = [t];
  }
  get textContent() {
    return this.children.map((c) => (typeof c === "string" ? c : c.textContent)).join("");
  }
  all(pred) {
    const kids = this.children.filter((c) => typeof c !== "string");
    return [...(pred(this) ? [this] : []), ...kids.flatMap((c) => c.all(pred))];
  }
}
const doc = { createElement: (t) => new Node(t), createElementNS: (_, t) => new Node(t) };

test("a rendered row opens links in a new tab and says whose move it is", () => {
  const mine = fromRest(REPO, pull({ user: { login: "jgchn" }, draft: true }), [
    review("jgchn", `**Verdict:** Continue (1 blocking)\n${MARKER}`, "2026-12-01T21:00:00Z"),
  ]);
  const row = renderRow(doc, rowModel(mine, cfg, NOW), mine, cfg);
  assert.equal(row.className, "s-row r-mine is-draft"); // a draft is a gray title, no badge
  assert.equal(row.all((n) => n.className === "draft").length, 0);
  assert.deepEqual([row.dataset.lane, row.dataset.why, row.dataset.since], ["me", "feedback", "2026-12-01T21:00:00Z"]);
  const links = row.all((n) => n.tag === "a");
  assert.deepEqual(
    links.map((a) => a.href),
    ["https://github.com/inference-sim/inference-sim/pull/101", "https://github.com/inference-sim/inference-sim"],
  );
  assert.ok(links.every((a) => a.target === "_blank" && a.rel === "noopener noreferrer"));
  for (const s of ["Add <prefix> cache & routing", "#101", "You", "Draft", "Changes needed", "1 blocking"]) {
    assert.ok(row.textContent.includes(s), s);
  }
  const clocks = row.all((n) => n.className.startsWith("clock"));
  assert.deepEqual([clocks[0].className, clocks[0].textContent], ["clock warn", "16h since feedback"]);
});

test("one search covers every watched repo", () => {
  const url = new URL(searchUrl(["inference-sim/inference-sim", "inference-sim/accuracy-dashboard"]));
  assert.equal(url.pathname, "/search/issues");
  assert.equal(
    url.searchParams.get("q"),
    "is:pr is:open repo:inference-sim/inference-sim repo:inference-sim/accuracy-dashboard",
  );
  assert.equal(url.searchParams.get("sort"), "updated");
});

function item(repo, number, updated) {
  return { repository_url: `https://api.github.com/repos/${repo}`, number, updated_at: updated };
}

test("search diffs find new, updated, and closed PRs", () => {
  const known = new Map([
    ["inference-sim/inference-sim#1", "2026-12-01T00:00:00Z"],
    ["inference-sim/inference-sim#2", "2026-12-01T00:00:00Z"],
    ["inference-sim/inference-sim#3", "2026-12-01T00:00:00Z"],
    ["inference-sim/inference-sim#4", "2026-12-01T00:00:00Z"],
  ]);
  const items = [
    item("inference-sim/inference-sim", 1, "2026-12-01T00:00:00Z"), // unchanged
    item("Inference-Sim/inference-sim", 2, "2026-12-02T00:00:00Z"), // updated, other case
    item("inference-sim/inference-sim", 3, "2026-11-30T00:00:00Z"), // search lagging
    item("inference-sim/inference-sim", 5, "2026-12-02T00:00:00Z"), // new
  ];
  const result = { total_count: 4, incomplete_results: false, items };
  assert.deepEqual(diffSearch(known, result), {
    changed: ["inference-sim/inference-sim#2", "inference-sim/inference-sim#5"],
    removed: ["inference-sim/inference-sim#4"],
  });
  for (const partial of [{ ...result, incomplete_results: true }, { ...result, total_count: 150 }]) {
    assert.deepEqual(diffSearch(known, partial).removed, []); // can't tell what closed
  }
});

test("a budget waits for its reset once spent", () => {
  const b = new Budget(60);
  assert.ok(b.canSpend(4, NOW));
  b.update(new Headers({ "x-ratelimit-remaining": "3", "x-ratelimit-reset": String(NOW / 1000 + 600) }));
  assert.ok(b.canSpend(2, NOW) && !b.canSpend(4, NOW));
  assert.ok(b.canSpend(4, NOW + 600_000));
  b.update(new Headers({}));
  assert.equal(b.remaining, 3);
});

test("a pasted token is trimmed and must look like a GitHub token", () => {
  const pat = `github_pat_${"A1b2".repeat(10)}`;
  assert.equal(cleanToken(`  ${pat}\n`), pat);
  assert.equal(cleanToken("ghp_" + "x".repeat(36)), "ghp_" + "x".repeat(36));
  assert.equal(cleanToken("short"), null);
  assert.equal(cleanToken(`${pat}\r\nX-Injected: 1`), null); // never a second header
  assert.equal(cleanToken(undefined), null);
});

class MemoryStorage {
  constructor() {
    this.items = new Map();
  }
  getItem(k) {
    return this.items.has(k) ? this.items.get(k) : null;
  }
  setItem(k, v) {
    this.items.set(k, v);
  }
  removeItem(k) {
    this.items.delete(k);
  }
}

test("the token round-trips through storage and blocked storage is no token", () => {
  const storage = new MemoryStorage();
  const pat = "ghp_" + "y".repeat(36);
  assert.equal(loadToken(storage), null);
  assert.ok(saveToken(storage, pat));
  assert.equal(storage.getItem(TOKEN_KEY), pat);
  assert.equal(loadToken(storage), pat);
  assert.ok(saveToken(storage, null));
  assert.equal(loadToken(storage), null);
  storage.setItem(TOKEN_KEY, "not a token");
  assert.equal(loadToken(storage), null);
  const blocked = {
    getItem() {
      throw new Error("SecurityError");
    },
    setItem() {
      throw new Error("SecurityError");
    },
  };
  assert.equal(loadToken(blocked), null);
  assert.equal(saveToken(blocked, pat), false);
  assert.equal(loadToken(null), null);
});

test("requests carry the token only when there is one, with its budgets", () => {
  assert.deepEqual(requestHeaders(null), { Accept: "application/vnd.github+json" });
  assert.equal(requestHeaders("ghp_abc").Authorization, "Bearer ghp_abc");
  const anon = budgets(null);
  const mine = budgets("ghp_abc");
  assert.deepEqual([anon.search.remaining, anon.core.remaining], [10, 60]);
  assert.deepEqual([mine.search.remaining, mine.core.remaining], [30, 5000]);
});
