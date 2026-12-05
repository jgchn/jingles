---
kind: agent
name: daily-digest
description: "Posts one Slack message each morning about the last 24 hours of Jingles runs: runs per agent and their outcomes, PRs that reached READY, failures worth a look, and the cost. Ends with a STATUS line."
runtime: script
run: digest.py
# 8am New York time; a slot missed while the controller was down still runs up to 3h late.
source: { schedule: "0 8 * * *", tz: America/New_York, catch_up: 3h }
result_line: STATUS
ends:
  DONE: {}
---
# The daily digest

A schedule agent: its subject is the day's 8am slot, not a PR, so every call it makes is off its subject's connection. The script, not a model, writes the message. It reads the last 24 hours of runs from the jingles API (`GET /jingles/runs`, the engine's own record: agent, subject, outcome, times, cost; never a transcript) and posts one message to the `slack-digest` connection: runs per agent and their outcomes, PRs that reached READY, runs that failed or ended BLOCKED or REJECT, and the total cost. A day with no runs still gets a one-line "nothing ran", so silence means the digest itself did not run.

It is on only when the deploy configures `slack-digest` (engine/deploy/README.md); without it, configure drops its grant.
