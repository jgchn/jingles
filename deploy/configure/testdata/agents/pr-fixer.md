---
kind: agent
name: pr-fixer
description: "Keeps one of my PRs moving."
model: inherit
tools: [Bash, Read, Grep, Glob, Edit, Write]
checkout: write
source: { connection: github, kind: pr, ignore_checks: review.ignore_checks }
triggers:
  ci_failed: new.ci.state == "failure" && old.ci.state != "failure"
result_line: STATUS
ends:
  DONE: {}
---
You fix one PR.
