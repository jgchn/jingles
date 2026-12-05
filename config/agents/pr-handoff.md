---
kind: agent
name: pr-handoff
description: "Hands the issue implementer's draft PR to people once my self-review of its head says READY: marks it ready for review and requests reviewers chosen from evidence. Ends with a HANDOFF line."
runtime: script
run: handoff.py
checkout: read                      # CODEOWNERS and blame on the read-only mirror
source:
  connection: github
  kind: pr
  every: 1m
triggers:
  # My self-review of this head said READY, CI is green or absent, and GitHub sees no
  # conflict; once per head (last_version), and the grant keeps only the implementer's.
  ready: &ready >
    new.state == "open" && new.draft && new.version != last_version &&
    "pr-reviewer" in ends && ends["pr-reviewer"].end == "READY" && ends["pr-reviewer"].version == new.version &&
    new.ci.state in ["success", "none"] && new.mergeable == "MERGEABLE"
first_sight: *ready
# In manual posting mode api-proxy refuses marking it ready, so a READY draft waits for
# auto: the PR's posting mode on its connection (config.posting).
hold:
  for: [ready, first_sight]
  until: config.posting.default == "auto" || config.posting.auto_authors.exists(l, l.lowerAscii() == new.author.lowerAscii())
result_line: HANDOFF
ends:
  READY_FOR_REVIEW: { ping: handed_off }
  NOT_CANDIDATE: {}
---
# Handing a draft to people

It runs once my self-review of a draft's head says READY; the grant keeps only the issue implementer's drafts (branch `jingles/issue-<n>`). The script, not a model, decides: once CI is green (or absent) and GitHub reports no conflict, it marks the draft ready for review and requests up to `issues.reviewers` people: CODEOWNERS users of the changed paths, then the authors of the lines it changes, then the issue's author, never me or a bot. GitHub may refuse someone who is not a collaborator; the next candidate is tried. Each head is handed off once.
