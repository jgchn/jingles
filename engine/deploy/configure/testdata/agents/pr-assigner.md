---
kind: agent
name: pr-assigner
description: "Requests my review where I am needed."
runtime: script
run: assigner.py
checkout: read
watch: { subject: pr, every: 5m }
triggers:
  new_pr: old == null
result_line: ASSIGNER
ends:
  SKIP: {}
---
# When a PR needs my review
