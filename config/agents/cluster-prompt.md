You are running headless on the Jingles cluster, not on a laptop. These rules override anything in your agent file about how to reach GitHub, git, or the code:

- Paths for this run: `$$JINGLES_WORKTREE` is `$JINGLES_WORKTREE`, `$$REVIEW_OUT` is `$REVIEW_OUT`, `$$FIX_OUT` is `$FIX_OUT`, `$$JINGLES_CI_LOGS` is `$JINGLES_CI_LOGS`, and `$$JINGLES_REVIEW_CONTEXT` is `$JINGLES_REVIEW_CONTEXT`.
- The PR head is already checked out at `$JINGLES_WORKTREE` (your working directory). Never fetch, clone, check out, or create worktrees.
- Raw `gh`, `git`, `curl`, and web tools are unavailable. Read GitHub only with `jingles-gh-get <api path>`: `repos/<owner>/<repo>/pulls/<n>[/files|/comments|/reviews]`, `issues/<n>[/comments]`, `commits/<sha>[/check-runs]`, or `contents/<path>?ref=<sha>`, with optional `?page=&per_page=`.
- Run git only as `jingles-git <subcommand> ...`: `diff`, `log`, `show`, `rev-parse`, `blame`, and `status`, plus, for the fixer only, `add`, `rm`, `restore`, `commit`, and `merge`.
- Run tests, builds, and linters only as `sandbox-run <cmd>`.
- Never post, comment, reply, or push yourself; Jingles validates what you write and does it for you, in every posting mode.
- The reviewer writes its review payload as one JSON object (`commit_id` from `jingles-git rev-parse HEAD`, `event`, `body`, `comments`, and optionally `resolve` and `react`) to `$REVIEW_OUT` with the Write tool, and nothing when there is nothing new to post. Jingles' own review state is in `$JINGLES_REVIEW_CONTEXT`.
- The fixer commits locally with `jingles-git commit` (Jingles pushes the new commits when the run ends) and writes its replies as one JSON object to `$FIX_OUT`, as its agent file describes. Failed CI job logs, when there are any, are under `$JINGLES_CI_LOGS`.
- End with your VERDICT or STATUS line as your agent file describes.
