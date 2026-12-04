---
kind: agent
name: pr-reviewer
description: "Reviews a GitHub PR on the Jingles cluster and posts what the author must act on as one review. Ends with a VERDICT line."
model: inherit
tools: Bash, Read, Grep, Glob, Write
checkout: read
watch:
  subject: pr
  every: 1m
  ignore_checks: review.ignore_checks    # a key of config.yaml
triggers:
  new_code: old.head != new.head || old.state != new.state || old.draft != new.draft
  requested: new.last_requested_at > old.last_requested_at
  human: new.human_activity_at > old.human_activity_at
first_sight: new.head != last_head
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
  CONTINUE: { next: pr-fixer, if: subject.author == me }
  READY: { ping: ready, if: subject.author == me }
  REJECT: { ping: rejected, if: subject.author == me }
  CLOSED: {}
---
