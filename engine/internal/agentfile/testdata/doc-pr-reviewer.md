---
kind: agent
name: pr-reviewer
description: "Reviews a GitHub PR on the Jingles cluster and posts what the author must act on as one review. Ends with a VERDICT line."
model: inherit
tools: Bash, Read, Grep, Glob, Write
checkout: read
source:
  connection: github
  kind: pr
  every: 1m
  ignore_checks: review.ignore_checks    # a key of config.yaml
triggers:
  new_code: old.version != new.version || old.state != new.state || old.draft != new.draft
  requested: new.last_requested_at > old.last_requested_at
  human: new.activity_at > old.activity_at
first_sight: new.version != last_version
hold:
  for: [new_code, first_sight]
  until: >
    new.ci.state == "success" ||
    (new.ci.state == "none" && held_for >= duration("5m"))
  ack:
    match: '(?i)\b(ptal|re-?review|take another look)\b'
    reaction: eyes
result_line: VERDICT
ends:
  CONTINUE: { next: pr-fixer, if: subject.author == me, do: github.dismiss_stale_approvals }
  READY:
    ping: ready
    if: subject.author == me
    until: new.ci.state in ["success", "none"] && new.mergeable == "MERGEABLE"
  REJECT: { ping: rejected, if: subject.author == me, do: github.dismiss_stale_approvals }
  CLOSED: {}
---
