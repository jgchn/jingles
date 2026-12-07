---
kind: agent
name: pr-branch-cleanup
description: "Deletes the head branch of a merged or closed PR in a watched repo, anyone's, once nothing else needs it: the branch still points at the PR's last head, it is not the default branch, and no open PR uses it. Ends with a CLEANUP line."
runtime: script
run: branch_cleanup.py
checkout: none                      # it reads only GitHub, through api-proxy
source:
  connection: github
  kind: pr
  every: 1m
  closed_within: 30d                # at first deploy, the PRs closed in the last 30 days
triggers:
  # The PR merged or closed. A reopen and a second close run it again, which then
  # finds the branch gone or still needed.
  closed: >
    old.state == "open" && new.state != "open" &&
    (config.posting.default == "auto" || config.posting.auto_authors.exists(l, l.lowerAscii() == new.author.lowerAscii()))
first_sight: >
  new.state != "open" &&
  (config.posting.default == "auto" || config.posting.auto_authors.exists(l, l.lowerAscii() == new.author.lowerAscii()))
result_line: CLEANUP
ends:
  DELETED: {}
  KEPT: {}
  GONE: {}
---
# Cleaning up merged and closed PRs' branches

It runs when any PR from a branch in a watched repo merges or closes, mine or anyone else's; forks are out of reach. The delete goes up as me. The script, not a model, decides. It deletes the PR's head branch only when all of these hold, and the grant's `closed-head` scope checks them again on the delete:

- The PR is still merged or closed (a reopen keeps the branch).
- The branch is the PR's own head branch, in the PR's repo, and is not the default branch.
- The branch still points at the PR's last head, so no commit pushed after the close is lost.
- No open PR uses the branch as its head or its base (deleting a base branch would close those PRs).

GitHub refuses to delete a protected branch, and the script keeps it then. A deleted branch can be restored from the PR page ("Restore branch"), since the PR keeps its commits. In manual posting mode it never runs, since api-proxy would refuse the delete.

The last line on stdout is the result line:

    CLEANUP: DELETED (<branch>)
    CLEANUP: KEPT (<why>)
    CLEANUP: GONE (<branch> was already deleted)
