# Repository Rules

## Branch & Thread Cleanup

Keep `master` as the only persistent branch locally and on GitHub (`origin`).

Whenever a thread or feature branch (including `t3/*` worktree branches) is merged into `master`:

1. **Delete on GitHub:** Merge PRs with `--delete-branch` (GitHub's "Automatically delete head branches" setting is also enabled), or delete the remote branch directly:
   ```bash
   git push origin --delete <branch>
   ```
2. **Delete locally:** Remove the branch's worktree (if it has one and is no longer active) and delete the local branch:
   ```bash
   git worktree remove <worktree-path>   # if checked out in a worktree
   git branch -d <branch>                # use -D after a squash merge once verified in master
   ```
3. **Prune stale refs:**
   ```bash
   git fetch --prune
   ```

Never delete `master`, and never delete branches with unmerged changes unless explicitly requested.
