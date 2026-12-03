// scripts/pages_live.mjs, the board's live layer: its parsing must agree with build_pages.py.
// Run with `make test-js` (node --test). The config mirrors what build_pages._config embeds;
// tests/test_build_pages.py checks the embedded copy against the Python patterns.

import assert from "node:assert/strict";
import { test } from "node:test";

import {
  age,
  Budget,
  ciRollup,
  compile,
  diffSearch,
  fromRest,
  hasMarker,
  href,
  rowModel,
  searchUrl,
  verdict,
} from "../scripts/pages_live.mjs";

const cfg = compile({
  owner: "jgchn",
  teams: ["inference-sim/maintainers"],
  repos: ["inference-sim/inference-sim"],
  snapshot: "2026-12-02T13:00:00Z",
  marker: String.raw`<!-- pr-reviewer sha=\S+ draft=\d+ -->`,
  verdict: String.raw`\*\*Verdict:\*\*\s*(Continue|Waiting on CI|Ready to merge|Recommend rejecting)\b\s*(?:\((.*)\))?`,
  verdicts: {
    "Ready to merge": ["v-ready", "Ready to merge"],
    Continue: ["v-cont", "Changes needed"],
    "Waiting on CI": ["v-cont", "Waiting on CI"],
    "Recommend rejecting": ["v-reject", "Recommend rejecting"],
  },
  ci: {
    SUCCESS: ["pass", "Passing"],
    FAILURE: ["fail", "Failing"],
    ERROR: ["fail", "Failing"],
    PENDING: ["pending", "Running"],
    EXPECTED: ["pending", "Running"],
  },
});
const MARKER = "<!-- pr-reviewer sha=abc123 draft=7 -->";
const NOW = Date.parse("2026-12-02T13:00:00Z");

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
  const pr = fromRest("inference-sim/inference-sim", pull(), reviews, null);
  assert.deepEqual(verdict(pr, cfg), ["v-cont", "Changes needed", "2 blocking, 1 should fix"]);
  pr.reviews = [{ author: "jgchn", body: `No verdict here\n${MARKER}` }];
  assert.deepEqual(verdict(pr, cfg), ["v-none", "Reviewed", "No verdict line"]);
});

test("without a marked review, the detail says who was asked", () => {
  const base = fromRest("inference-sim/inference-sim", pull(), [], null);
  assert.deepEqual(verdict(base, cfg), ["v-none", "Not reviewed yet", ""]);
  assert.deepEqual(verdict({ ...base, requested: [] }, cfg), [
    "v-none",
    "Not reviewed yet",
    "No reviewer requested",
  ]);
  assert.deepEqual(verdict({ ...base, requested: ["carol"] }, cfg), [
    "v-none",
    "Not reviewed yet",
    "Not requested from jgchn",
  ]);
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

test("a row shows the PR with my requests highlighted", () => {
  const pr = fromRest("Inference-Sim/inference-sim", pull({ draft: true }), [], "PENDING");
  const m = rowModel(pr, cfg, NOW);
  assert.equal(m.key, "inference-sim/inference-sim#101");
  assert.equal(m.title, "Add <prefix> cache & routing"); // set as textContent, never as HTML
  assert.deepEqual(m.reviewers, [
    { name: "JGCHN", me: true },
    { name: "@maintainers", me: true },
  ]);
  assert.deepEqual(m.ci, ["pending", "Running"]);
  assert.equal(m.draft, true);
  assert.equal(m.age, "12d");
  assert.deepEqual(rowModel({ ...pr, ci: null }, cfg, NOW).ci, ["none", "No checks"]);
});

test("ages and links match the build", () => {
  assert.equal(age("2026-12-02T12:59:00Z", NOW), "0h");
  assert.equal(age("2026-12-02T13:30:00Z", NOW), "0h"); // clock skew
  assert.equal(age("2026-12-01T14:00:00Z", NOW), "23h");
  assert.equal(age("2026-12-01T13:00:00Z", NOW), "1d");
  assert.equal(href("https://github.com/a/b/pull/1"), "https://github.com/a/b/pull/1");
  assert.equal(href("javascript:alert(1)"), "#");
  assert.equal(href("https://github.com.evil.example/x"), "#");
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
