# Jingles Board: the saved design

The Jingles Board was a public web page on GitHub Pages that showed my review load and turnaround across the watched repos. It is paused: its workflows, build script, page template, live layer, tests, and fixtures were removed in [#44](https://github.com/jgchn/jingles/issues/44), and the published page was taken down. This document keeps everything needed to rebuild it without reading the old code. The code itself is at the last commit that had it, [`4c6369e`](https://github.com/jgchn/jingles/tree/4c6369e) (see [Recovering the code](#recovering-the-code)).

When it comes back, it is an agent on the engine, not an adapter: a schedule-triggered script agent that reads public GitHub data and publishes the page through an action on a GitHub connection. Its grant allows only public reads and that one publish, so the public-data-only rule below becomes something the engine enforces rather than a promise of the script.

| Light | Dark |
|---|---|
| ![The last published board, light theme](board/board-light.png) | ![The last published board, dark theme](board/board-dark.png) |

Both screenshots are of the last published page (built Dec 5, 2026, 1:59 AM EST), at 1280px wide. The light one is the live page; the dark one is the same page with its theme set to dark.

## What it is for

A public, shareable view of my review load and turnaround: how fast I review what is asked of me, how fast my own PRs get reviewed and merged, and, right now, which open PRs are waiting on me and for how long. It is for me first (what needs me next) and for anyone I share it with (teammates and reviewers seeing where a PR stands and how quickly reviews come back), without logging in anywhere.

## The public-data-only rule

- The page is built only from public GitHub data: PRs, reviews, review requests, timeline events, and CI status of the watched repos. Nothing on the cluster feeds it, and nothing it shows comes from Jingles' database.
- It must never show drafts (reviews Jingles wrote that I have not submitted), transcripts, costs, or internal hostnames. Verdicts come only from reviews I submitted that carry a Jingles marker, so an unsubmitted pending review can never show.
- The build's token (the workflow's own `GITHUB_TOKEN`) only raises the rate limit; it reads nothing a visitor couldn't.
- All text is escaped: every value in the HTML goes through HTML escaping (quotes included), the embedded config JSON escapes `<` as `<` so it can't close its `<script>` element, and the live layer builds rows with `textContent` only, never `innerHTML`.
- Every link must point at `https://github.com/`; anything else becomes `#`. Every PR and repo link opens in a new tab with `rel="noopener noreferrer"`, so the page never hands GitHub a reference back to itself.
- The footer says so: "Built from public GitHub data only. Drafts, transcripts, and costs never appear here." and "Verdicts come from reviews `<owner>` has posted with Jingles; unposted drafts stay private on GitHub."

## Data and how it was built

A workflow ran a script (Python, standard library plus `httpx`) that wrote three files: `index.html`, `live.js` (the live layer), and `logo.svg` (the Chime logo). One GraphQL query per page of 25 PRs, per repo, ordered by `UPDATED_AT` descending, fetched for each PR: number, title, URL, state, `isDraft`, created, updated, and merged times, the author (login and type, to tell bots), pending review requests (users and teams), up to 100 timeline items of types `READY_FOR_REVIEW_EVENT` and `REVIEW_REQUESTED_EVENT` (with who was requested, a team as `org/slug`), up to 100 reviews (author, state, submitted time, body, URL), and the head commit's `statusCheckRollup` state with the start times of its check runs and statuses. Paging stopped once a page ended with a PR updated more than 60 days ago; open PRs were always kept.

- A PR's **start** is its first `ready_for_review` event if it has one, else when it was opened; a PR still in draft with no such event has no start.
- **Bots** are authors whose type is `Bot` or whose login ends in `[bot]`.
- Pending reviews (state `PENDING` or no submitted time) were ignored.
- Rate limits (403, 429, or a `RATE_LIMITED` GraphQL error) were waited out, using `Retry-After`, else `x-ratelimit-reset` when `x-ratelimit-remaining` was 0, else 60s times the attempt, capped at 300s; 5xx retried with backoff; at most 5 tries, then the build failed.
- `index.html` loaded `live.js` and `logo.svg` with a `?v=` of the first 10 hex characters of each file's SHA-256, since GitHub Pages lets browsers cache files for 10 minutes and a new page must not get an old `live.js`.

## The page, top to bottom

One column, at most 1180px wide, with a 16px side gutter (or the safe-area inset, if larger): header, turnaround cards, toolbar, the four lanes, repo turnaround, footer.

### Header

- Left: the Chime logo (34px) and **Jingles Board**, with "Board" in the accent color.
- Top right: a theme toggle (a moon in light mode, a sun in dark mode) and a GitHub icon linking to the Jingles repo (the workflow's own repository).
- Beside them: the live status pill (below), "Updated **Dec 5, 2026, 1:59 AM EST**" (the build time in the configured time zone, 12-hour clock), and, only when it applies, the token button.
- The token form takes a full-width row of its own, so it never squeezes the title.
- Under 640px the status and "Updated" move to their own row under the title.

### Turnaround cards

Three cards in a row (stacked under 900px), over the last 30 days, each with a big median, a trend pill, a sparkline, and one line of detail. One caption under the row: "Last 30 days; arrows compare with the 30 days before."

How samples are counted:

- A sample belongs to the window in which it **ended** (a review submitted, a PR merged): the current window is the 30 days before the build, the previous window the 30 days before that. A sample at or after the build time counts in neither.
- The big number is the median of the current window's samples, or "none".
- The trend is the current median minus the previous median, shown only when both windows have samples: under 0.05h is "no change" (gray); slower is an up arrow in red; faster is a down arrow in green, each with the amount.
- Durations read as `N.Nh` under 10 hours, `Nh` under 24, then `N.Nd` days.
- The sparkline plots the median of each 24-hour slice of the last 30 days, oldest first, skipping days with no samples, as a line over a lightly filled area with a dot on the last point (scaled to 110% of the highest day). With no samples at all, the space stays empty.

| Card | One sample | Detail line |
|---|---|---|
| **Your reviews** | On a PR someone else authored: from the first time my review was requested (me, or one of my teams, from the timeline) to my first review submitted at or after that request | "Median to first review · 88% within 24h": the share of the current window's samples at or under the target |
| **Your PRs get reviewed in** | On my PR: from its start to the first review by someone other than me who isn't a bot | "Median over N PRs" |
| **Your PRs merge in** | On my PR: from its start to its merge | "Median over N merged" |

### Toolbar

All in the browser; nothing changes for the build.

- **Search** ("Search title, #number, author, repo"): a case-insensitive substring match against the row's title, `#number`, author, and `owner/repo`.
- **Filter** (a segmented control): All, To review, Mine, Others, each with a count. To review is PRs where my review is waiting (the lane rule below), Mine is my PRs, Others is the rest. Counts follow the search and repo filter but not the role filter itself, so they say what each choice would show.
- **Repo**: "All repos" or one repo by name. Choosing one shows a removable chip ("repo name ×") beside the toolbar. Clicking a repo name in any row filters to it too; the small icon beside the name opens the repo on GitHub instead.
- **Sort**, within each lane: **Repo** (the default: by repo, newest PR first), **Waiting longest** (wait clock start, oldest first, then opened), **Oldest opened**, **Recently updated**.
- Lane counts show the rows left visible. A lane with nothing visible hides, except Your move, which always shows.
- Both selects are replaced by a button and a menu drawn in the page's style (a native select's list can't be styled). The hidden select stays the source of truth, so without the script the native one still works. The menu follows the listbox pattern: arrow keys, Home and End, Enter or Space to pick, Escape to close, and a click outside closes it.
- A reload restores the search, repo, and sort the browser kept in the form fields.

### Lanes by whose move it is

Every open PR sits in exactly one lane, with a wait clock from when that move started. Lanes in page order: **Your move** (hand icon, teal), **Their move** (hourglass, gray), **Waiting on CI** (dashed circle, gray), **Ready to merge** (merge icon, green), each heading with a count. Empty lanes hide, except Your move, which then says "You're all caught up." with a check.

The rules, in the order they are tried (first match wins). Terms:

- **CI state** from the head commit's rollup: `SUCCESS` is passing; `FAILURE` or `ERROR` failing; `PENDING` or `EXPECTED` running; anything else, or no rollup, none.
- **CI start**: the earliest start of a check run or status on the head, else the PR's start (or opened).
- **My verdict**: the verdict line of my latest submitted review that carries a Jingles marker (below), if it has one.
- **Standing change request**: each reviewer's latest approval or change request counts, leaving out bots and the author; a change request stands unless that reviewer has been asked to review again (is among the pending requests).
- **Approval**: the latest approval, unless any change request stands.
- **My pending request**: my review is pending, directly or through one of my teams (a pending team request is named `@slug`), and I haven't reviewed since it was asked. It was asked at the latest request event for me or my teams, else at the PR's start, else when it opened. If I have reviewed since, it still counts when I am requested directly, from my last review, since GitHub clears a direct request when I review, so a pending one came after it even when its event isn't among those loaded.

| # | When | Lane | Clock starts | Clock text |
|---|---|---|---|---|
| 1 | My PR, with any of: a standing change request, my own Continue verdict, failing CI | Your move | The earliest of those (the change request's or my review's time, or CI start) | "Nh since feedback", or "Nh with failing CI" |
| 2 | Someone else's PR with my pending request | Your move | When it was asked | "Nh waiting on you" |
| 3 | Someone else's PR whose verdict from me is Continue or Recommend rejecting | Their move | That review | "Nh with author" |
| 4 | My verdict is Ready to merge (or, with no verdict from me, there is an approval), and CI is passing or none | Ready to merge | That review | "ready Nh" |
| 5 | CI is running | Waiting on CI | CI start | "Nh with CI" |
| 6 | Reviewers are requested | Their move | The later of the latest request event and the PR's start | "Nh awaiting review" |
| 7 | Anything else | Their move | The PR's start (or opened) | "Nh with author" |

A Continue or Recommend rejecting verdict from me never makes a PR ready, even with an approval from someone else. Rows within a lane were built sorted by repo, newest PR first.

### Wait clocks and their colors

- The duration reads as `Nm` under an hour, `N.Nh` (rounded down to a tenth) under 10 hours, `Nh` under 48 hours, then `N.Nd` days (rounded down to a tenth).
- Only Your move colors its clock, against the target (24 hours by default): green under half the target, amber from half the target, and red, with an alert triangle in place of the clock icon, at or past the target.
- Every other lane shows its clock in gray at normal weight: those waits are someone else's.
- Clocks tick in the browser every 5 seconds, so the page never shows a stale wait.

### Rows

Three columns (title and details, 170px for the clock, 190px for the verdict), stacking to one column under 900px:

- **Title**: links to the PR in a new tab ("Opens in a new tab"), with a small external-link icon.
- **Detail line**: a CI icon (green check passing, red x failing, amber dashed circle running, gray dashed circle no checks) labeled "CI passing" and so on for hover and screen readers; `#number` in the mono font; the repo name (a button that filters to it) with an external-link icon that opens the repo; then the author's login, or a violet **YOU** tag on my PRs.
- **Wait clock**, as above.
- **Verdict**: a chip with the verdict and its detail in small gray text under it. Verdict lines were parsed with `\*\*Verdict:\*\*\s*(Continue|Ready to merge|Recommend rejecting)\b\s*(?:\((.*)\))?` from the body of my latest submitted review whose last line was a marker. Ready to merge is a green chip with a check, Continue an amber chip reading **Changes needed** with a speech bubble, Recommend rejecting a red chip with an x.
- **Without a verdict**, no chip: a plain gray reason instead. A marked review with no verdict line says "No verdict line". With no marked review, the first that applies: "Changes requested by `<login>`", "Approved by `<login>`", "No reviewer requested", on my PR "Waiting on `<requested>`", "Requested directly", "Requested via `@team`", else "Not requested from `<owner>`".
- The marker pattern was `<!-- pr-reviewer sha=\S+ draft=\d+ -->`, the Python controller's. The Go engine marks its reviews `<!-- pr-reviewer run=N call=K sha=... -->`, so a rebuilt board must match that form (or any line starting `<!-- pr-reviewer`), or it shows no verdicts.

### Repo turnaround

A table titled **Repo turnaround**, with the caption "Last 30 days, median first, average after. Change vs the previous 30 days." Columns: Repo, Time to first review, Time to merge, PRs opened, PRs merged. One row per watched repo (its name links to the repo on GitHub), then a bold total row, "All three" when there are three repos, else "All repos".

- These cover every PR in the repo, not only mine and not only those I review.
- Time to first review is from the PR's start to the first review by someone other than the author who isn't a bot; time to merge from the start to the merge. Each cell shows the median, then in gray "avg" and the mean, the trend, and the sample count; "none" without samples.
- PRs opened and PRs merged count those created and merged in the current window.
- The table scrolls sideways on narrow screens (it has a 560px minimum width).

## The live layer

The built page is a snapshot. `live.js` (a module, about 950 lines) ran the toolbar and kept the lanes, clocks, and verdicts current from GitHub's public REST API in the viewer's browser. It read the owner, teams, repos, snapshot time, target, the marker and verdict patterns, and the label tables from a JSON block the build embedded, so both sides read reviews and assign lanes by the same rules. The turnaround cards and the repo table changed only when the workflow rebuilt the page.

### What it refreshes, and how often

- **Every 30 seconds** while the tab is visible: one search, `is:pr is:open repo:<each watched repo>`, sorted by update, 100 per page. A PR is changed when it is new or its `updated_at` is later than the row's (an older one is ignored, since search can lag). Rows are removed only when the result is complete (not `incomplete_results`, and every match fit on the page).
- **A new or updated PR costs 5 core requests**: the PR (if it is no longer open its row goes), then at once its reviews, its issue events (for review requests and ready-for-review), and its head commit's combined status and check runs. The CI state is rebuilt from those: any failing status, or a completed check run concluding `failure`, `timed_out`, `cancelled`, `action_required`, or `startup_failure`, is failing; else anything unfinished is running; else passing; nothing at all is none.
- **Running CI is re-read every 2 minutes** (2 core requests: the status and the check runs), since CI finishing doesn't change a PR's `updated_at`. A row from the snapshot, with no head SHA known yet, gets the full refresh instead.
- A refreshed PR is placed in the lane the rules pick, so it can change lanes, and its row flashes the accent tint for 2.4 seconds (no animation with reduced motion).
- Wait clocks tick every 5 seconds; the status pill refreshes every 5 seconds.
- Requests use `cache: "no-cache"`, so GitHub's 60-second cached answers are revalidated rather than reused.
- Hidden tabs don't poll. Coming back starts a poll at once if 30 seconds have passed, else when they will have.

### Request budgets

Every request counts against the viewer's own limits, never the build's. The layer tracks two budgets from GitHub's `x-ratelimit-remaining` and `x-ratelimit-reset` headers, and spends only when a budget has enough left or its reset has passed:

| | Search (per minute) | Core (per hour) |
|---|---|---|
| Without a token (per IP) | 10 | 60 |
| With the viewer's token | 30 | 5,000 |

When a budget runs out, its work waits for the reset: a search waits as a whole, and refreshes stay queued and are tried again on later polls. A 403 or 429 with no requests left is a wait, not an error; any other failure shows an error state and retries on the next poll.

The status pill (a colored dot and text, `role="status"`):

| State | Dot | Text |
|---|---|---|
| live | green | "Live · checked 12s ago" (or "connecting", "just now"), plus "· your token" with a saved token, or "· token rejected, removed" |
| waiting, search exhausted | amber | "Live updates resume at 3:05 PM" |
| waiting, core exhausted with work queued | amber | "Live · 4 waiting for GitHub's rate limit until 3:05 PM" |
| error | red | "Live updates unavailable, retrying" |
| paused | gray | "Live updates paused while this tab is hidden" |

### The viewer's token

- The token button, **Keep it live with a GitHub token**, appears only once a budget has paused updates (the waiting state), after GitHub rejected a token, or while the form is open, so nobody is asked for a token before they need one. With a token saved it reads **Remove my token**, and removes it.
- The form says: "Without a token, GitHub allows 60 requests an hour. Create one (public repositories, no permissions) for 5,000; it stays in this browser." It links to GitHub's fine-grained token page and has one password field and Save.
- A pasted token is trimmed and accepted only if it matches `^[A-Za-z0-9_]{20,255}$` (GitHub tokens are word characters: `ghp_...`, `github_pat_...`), so nothing else ever reaches a header; otherwise the field says "That doesn't look like a GitHub token".
- It is kept in the viewer's browser only, in `localStorage` under `jingles-board-token`, and sent only to `api.github.com` as `Authorization: Bearer`. Blocked storage just means no token is kept.
- A fine-grained token with public repositories read-only is enough, and safest, since every Pages site of an owner shares the `<owner>.github.io` origin and so its `localStorage`.
- A token GitHub rejects (401) is removed, the status says so, the button stays so a corrected one can be pasted, and the page goes on without one. A poll that started with an older token never removes one saved since.
- Saving or removing a token resets both budgets to that mode's limits; saving one also polls at once.

## Settings

| Setting | Default | What it does |
|---|---|---|
| Owner | the repo's owner | Whose reviews and PRs the board follows |
| Repos | `inference-sim/inference-sim`, `inference-sim/accuracy-dashboard`, `inference-sim/blis-config-search` | The watched repos, comma-separated |
| Teams | none | My teams as `org/slug`, comma-separated: team membership isn't public, so the board can't look it up |
| Time zone | `America/New_York` | For the "Updated" time |
| Target hours | `24` | The review turnaround target: colors Your move's clocks and sets the "within" share on Your reviews |
| Refresh minutes | `5` | Minutes between rebuilds |

They were repository variables (`JINGLES_OWNER`, `JINGLES_REPOS`, `JINGLES_TEAMS`, `JINGLES_TIMEZONE`, `JINGLES_TARGET_HOURS`, `JINGLES_REFRESH_MINUTES`), so a fork got its own board at `<owner>.github.io/<repo>` without editing anything. Pages needed one setting: Source "GitHub Actions".

### Why the cadence needed a ticker

The build workflow ran on a `*/30` cron schedule, on any push to `main` that changed the board's files, and by hand. GitHub runs schedules late or drops them: on 2026-12-03 the `*/30` schedule ran once in 8 hours, and the board kept showing a 21:44 snapshot. So a second workflow, the ticker, ran one long job that started the build workflow every refresh interval (`gh workflow run`, which a workflow's own `GITHUB_TOKEN` may trigger) for 5.5 hours, then started its own next run, staying under Actions' 6-hour job limit. A concurrency group kept one ticker going (a run arriving while one ticked waited, and only the newest waiting run was kept), its 2-hourly schedule only restarted a broken chain, and the build's own schedule stayed as a last fallback. The build's concurrency group canceled an older build in progress. A build took about 2 minutes, a public repo's Actions minutes are free, and GitHub's soft limit of 10 Pages builds an hour doesn't apply to a site its own Actions workflow publishes.

As an agent on the engine, the schedule source replaces all of this.

## Visual design

### Themes

Light by default whatever the OS says; the header toggle switches, and the choice is remembered in `localStorage` (`jingles-theme`). Colors are tokens on `:root`, redefined under `[data-theme="dark"]`, with `color-scheme` set to match.

| Token | Light | Dark | Used for |
|---|---|---|---|
| `--bg` | `#f6f8f8` | `#0f1514` | Page background, table head |
| `--surface` | `#ffffff` | `#161e1d` | Cards, controls |
| `--fg` | `#17201f` | `#e4ecea` | Text |
| `--muted` | `#5b6b69` | `#93a4a1` | Secondary text, idle clocks |
| `--line` | `#dde4e3` | `#263231` | Borders, row dividers |
| `--accent`, `--accent-soft` | `#0f766e`, `#e2f2ef` | `#4fd1c1`, `#123532` | Teal: links, focus, Your move, reviews waiting on me, Your reviews card |
| `--mine`, `--mine-soft` | `#5b4bc4`, `#ece9fb` | `#a99cff`, `#262145` | Violet: my PRs, the YOU tag, the reviewed-in card |
| `--ready`, `--ready-soft` | `#1a7f37`, `#dcf3e2` | `#5bd17a`, `#133a20` | Green: passing, ready, faster, on-time clocks, the merge card |
| `--cont`, `--cont-soft` | `#9a6700`, `#fbefd0` | `#e3b341`, `#3a2e0e` | Amber: changes needed, running CI, clocks past half the target |
| `--reject`, `--reject-soft` | `#c2362b`, `#fbe1de` | `#ff7b70`, `#431b18` | Red: failing, rejecting, slower, late clocks |
| `--none`, `--none-soft` | `#6b7775`, `#eceff0` | `#9aa7a5`, `#222c2b` | Gray: no checks, count pills, drafts |

### Type, icons, and cards

- Fonts from the wordmark: Baloo 2 for all text (800 weight for the title and the big numbers), JetBrains Mono for PR numbers and repo names; 14px body.
- Icons are inline SVG symbols (stroke 1.8, round caps): external link, clock, check, x, alert, dashed circle, user, repo, search, chevron, sort, up, down, speech bubble, merge, hand, hourglass, moon, sun, GitHub.
- Cards have 1px borders and 8px corners. Each turnaround card has its own color: a 3px bar along its top edge, a wash of the soft color fading into the surface, a 44px number, a pill trend in its own color, and a matching sparkline.
- Focus shows a 2px accent outline everywhere.

### Edge colors and drafts

- My PRs have a 3px violet (`--mine`) left edge; PRs waiting on my review a 3px teal (`--accent`) one. Others have none.
- Drafts have no badge: the row sits on the gray soft background and its title is gray at normal weight (accent on hover), so they read apart from ready PRs; screen readers get "(Draft)".

## The mockups compared in #15, and why lanes won

[#15](https://github.com/jgchn/jingles/issues/15) started from a board that was hard to act on: my review turnaround was one stat among several with no trend or target, my PRs looked like everyone else's, nothing showed what needed me now or how long it had waited, repo names weren't links, PR links opened in the same tab, and there was no filtering or sorting. An interactive mockup with made-up data ([`docs/mockups/board-redesign.html`](https://github.com/jgchn/jingles/blob/ac56a0c662ecd879ac72d55281c4fa5970e96744/docs/mockups/board-redesign.html), with [light](https://raw.githubusercontent.com/jgchn/jingles/ac56a0c662ecd879ac72d55281c4fa5970e96744/docs/mockups/board-redesign-light.png) and [dark](https://raw.githubusercontent.com/jgchn/jingles/ac56a0c662ecd879ac72d55281c4fa5970e96744/docs/mockups/board-redesign-dark.png) screenshots) compared three options in tabs:

| Option | Layout | What it brought |
|---|---|---|
| **A, Focus** | Sorted by who needs me: sections Waiting on your review, Your PRs, Other open PRs | A turnaround block led by my review median, with a 30-day histogram against the 24h target and a callout for requests over it; rows with a live wait clock colored green, amber, or red; a segmented filter with counts, a repo dropdown, sort, and repo chips on rows |
| **B, Table** | One sortable table with a faceted sidebar (involvement, repo, verdict, CI) and live counts | A KPI row with 30-day sparklines for my review time and my PRs' time to first review, and a "Waiting on you now" count; every column header sorting both ways; left edge stripes for my PRs (violet) and PRs waiting on my review (teal) |
| **C, Lanes** | Cards in four side-by-side lanes: Your move, Their move, Waiting on CI, Ready to merge | An "On the clock" timeline plotting every open request by hours waiting, with the target shaded; repo pills with counts; an "only PRs I'm on" switch |

The combined view won: **lanes from C, rows and toolbar from A, trend charts from B**. The reasons follow from the problems #15 set out. Lanes by whose move it is answer the question the old board couldn't, what needs me now, by putting it first and everything else after it; only Your move uses warning colors, so the page doesn't shout about waits that aren't mine. A's full-width rows read better than C's narrow cards and stack cleanly on a phone, and its one-row toolbar was simpler than B's sidebar. B's sparklines gave the trend the old stat lacked. C's timeline, A's histogram, and B's facets and per-column sorts were dropped as more than the page needed. [#16](https://github.com/jgchn/jingles/pull/16) built it; the shipped board also gave the merge card a sparkline, which the mockup left out.

## Recovering the code

Everything is at [`4c6369e`](https://github.com/jgchn/jingles/tree/4c6369e), the last commit with the board:

| Path | What it is |
|---|---|
| [`scripts/build_pages.py`](https://github.com/jgchn/jingles/blob/4c6369e/scripts/build_pages.py) | The build: the GraphQL query, the metrics, the lane rules (`move`), and rendering |
| [`scripts/pages_template.html`](https://github.com/jgchn/jingles/blob/4c6369e/scripts/pages_template.html) | The page template: all styles, the icon symbols, and the theme toggle |
| [`scripts/pages_live.mjs`](https://github.com/jgchn/jingles/blob/4c6369e/scripts/pages_live.mjs) | The live layer, served as `live.js`: polling, budgets, the token, the toolbar, and the dropdowns |
| [`tests/test_build_pages.py`](https://github.com/jgchn/jingles/blob/4c6369e/tests/test_build_pages.py), [`tests/test_pages_live.mjs`](https://github.com/jgchn/jingles/blob/4c6369e/tests/test_pages_live.mjs) | Their tests (pytest, and `node --test`) |
| [`tests/fixtures/pages/`](https://github.com/jgchn/jingles/tree/4c6369e/tests/fixtures/pages) | Recorded GraphQL pages the build tests read |
| [`.github/workflows/pages.yml`](https://github.com/jgchn/jingles/blob/4c6369e/.github/workflows/pages.yml), [`.github/workflows/pages-ticker.yml`](https://github.com/jgchn/jingles/blob/4c6369e/.github/workflows/pages-ticker.yml) | The build and ticker workflows |
| [`assets/chime-logo.svg`](https://github.com/jgchn/jingles/blob/4c6369e/assets/chime-logo.svg) | The logo and favicon (still in the repo) |
