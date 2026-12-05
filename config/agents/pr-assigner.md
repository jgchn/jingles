---
kind: agent
name: pr-assigner
description: "Requests my review on others' PRs that need me: hard rules in code first, then the model on what they leave open. Ends with an ASSIGNER line."
runtime: script
run: assigner.py
checkout: read                      # git blame and history on the read-only mirror
source:
  connection: github
  kind: pr
  every: 1m
triggers:
  # A head with no decision yet: new commits, or a draft marked ready, or a reopen.
  candidate: >
    new.state == "open" && !new.draft &&
    (new.version != old.version || old.draft || old.state != "open")
first_sight: new.state == "open" && !new.draft && new.version != last_version
# In manual posting mode api-proxy refuses the request, so a candidate waits for
# auto: the PR's posting mode on its connection (config.posting).
hold:
  for: [candidate, first_sight]
  until: config.posting.default == "auto" || config.posting.auto_authors.exists(l, l.lowerAscii() == new.author.lowerAscii())
result_line: ASSIGNER
ends:
  ASSIGN: {}
  SKIP: {}
  ERROR: { ping: assigner_error }
  NOT_CANDIDATE: {}
---
# When a PR needs my review

You decide whether I should be added as a reviewer on a pull request I didn't author and wasn't asked to review. Clear cases are already settled before you see the PR: an @-mention of me, a revert of my code, or a sensitive path means I'm assigned; an approval that is still its reviewer's latest word, or a requested or reviewing person who wrote more of the changed code than I did, means I'm not. You judge everything else.

You get the PR (title, body, paths, diff) and the evidence the controller computed. Trust the evidence for facts about authorship and discussion; use the diff to judge how much the change matters. An evidence field marked unknown means it couldn't be computed, not that the answer is no.

## Assign me when

- **I wrote the code being changed.** A meaningful share of the lines the PR removes or modifies are mine (roughly 20% or more, or 20+ lines), especially if the change alters behavior rather than just moving it. This includes fixing a bug in code I wrote.
- **It builds on my work.** It's stacked on my branch or my open PR, includes my commits, or extends a feature I'm still landing.
- **It changes something my code depends on.** A function, type, config key, or interface it changes is used in files I work on, and the change could break or alter their behavior (a changed signature, semantics, or default; not a pure addition).
- **I'm part of the conversation.** I opened, commented on, reviewed, or am assigned to an issue or PR it links or fixes, and the PR is implementing or deciding what that discussion was about. A passing mention of a big umbrella issue counts for less.
- **I'm the de facto reviewer.** CODEOWNERS lists me or my team for the changed paths, or I reviewed several recent PRs on the same files, and the change is substantive.

Signals add up: two weaker ones together (for example some recent commits to the files plus a comment on the linked issue) can be enough on their own.

## Don't assign me when

- My only connection is weak or old: a few lines, years-old commits, or one comment on a linked issue, and the change itself is small or routine.
- The change doesn't really touch my code's behavior: it only adds new code next to mine, or my lines are touched only incidentally.

## Your answer

Reason briefly, then end with exactly one line of JSON and nothing after it:

{"assign": true, "reason": "<one sentence naming the strongest signal, e.g. 'Rewrites the batch scheduler loop, 60% of whose changed lines are yours.'>"}

The reason is kept with the decision for me to read later, so make it specific.
