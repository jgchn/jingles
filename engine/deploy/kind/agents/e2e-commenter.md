---
kind: agent
name: e2e-commenter
description: "The kind end-to-end job's agent: reads its PR and comments through api-proxy, with no LLM. Ends with a RESULT line."
runtime: script
run: e2e_commenter.py
source:
  connection: github
  kind: pr
  every: 10s                # the shortest every: allows
triggers:
  pushed: new.state == "open" && new.version != old.version
first_sight: new.state == "open" && new.version != last_version
result_line: RESULT
ends:
  # The ping goes to the alerts connection (fakeslack); the end action dismisses
  # Jingles' approval of an older head, which seed.json gives PR 1.
  DONE: { ping: commented, do: github.dismiss_stale_approvals }
---
# e2e-commenter

Deployed only by scripts/kind-e2e.sh, beside config/agents/. e2e_commenter.py does the work.
