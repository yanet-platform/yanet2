---
name: yanet-ship
description: >-
  Publish runbook: land a verified change on main — branch from origin/main,
  stage only the approved files, open a scoped PR with gh, drive CI green,
  address every review/Codex finding, merge with the right strategy, clean up.
  Use whenever the user asks to ship, land, publish or merge ("create a PR",
  "оформи PR", "залей", "влей в main", "смержи").
---

# yanet-ship

Land a verified, review-approved change on `main`. Invoking this skill is the publish authorization: "create a PR" authorizes commit + push + PR + CI + addressing findings; "create and merge" / "влей в main" also authorizes merge + cleanup. You drive git and `gh` yourself; coders never commit.

## Non-negotiables

- Ship only a change that passed its gates and has a `yanet-review` `APPROVED` on the complete current candidate. Any file change after approval → rerun the affected gates and get a fresh review of what changed.
- Branch from **confirmed** `origin/main` (`git fetch origin main` first), never from the session's current HEAD. Publish from a dedicated worktree unless the user waived isolation for this task.
- Stage exactly the publish manifest: `git add <paths>` per file, never `git add -A`; never stage pre-existing dirty files or local-only ignored config; `git diff --cached --stat` before committing.
- Verify `git branch --show-current` before every commit, amend and push — a parallel actor can switch branches under you.
- Format C with the exact version the `C formatting` CI pins — the version named in the digest-pin comment in `.github/actions/clang-format/action.yml`; the pip `clang-format` package provides that version — never the system clang-format, which rewraps committed code the pinned one accepts and fails the CI. Before every push, dry-run the pinned binary (`clang-format --dry-run -Werror`) over the changed `.c`/`.h` files. When the pinned version cannot be installed or run, C changes are not ready to push: fix the environment or run the pinned docker image instead of substituting a manual format.
- No destructive git on a dirty tree (`reset --hard`, `checkout`, `restore`, `stash`); recovery recipes are in `references/branching-and-recovery.md`.
- Use the commit subject format for the PR title (see `AGENTS.md` → Commits & PRs). No AI footers.
- One logical change = one PR; out-of-scope prerequisites ship first in their own PR.
- Never merge with an unaddressed review finding, a red check (a proven flake is still red — fix or rerun it first), or a PR tied to a `needs-architect` issue (stop, leave it open, report).
- `reviewDecision: REVIEW_REQUIRED` blocks a normal merge; bypass it with `--admin` only when a repository administrator explicitly requests that override.
- Never delete a branch until `gh pr view --json state` says `MERGED`.

## PR description

Write in English for the reviewer. Explain why the change is worth making, not which files changed. Use these headings in order when creating or updating a PR. Release PRs use the [release template](../yanet-release/SKILL.md#rules) instead.

1. `## Problem` — Describe what fails or falls short, who is affected and why it matters.
2. `## Evidence` — Establish the baseline with a concrete code path, reproduction or measurement. Separate observations from suspected causes.
3. `## Solution` — Explain how the change addresses the problem and why this approach fits. State what stays compatible and how to migrate if it breaks compatibility.
4. `## Alternatives` — Explain the trade-off for each option actually considered. If none were considered, say so rather than inventing one.
5. `## Verification` — Report the checks run, their results and limits. Distinguish earlier revisions from the current one. For performance claims, give the workload, baseline, units and variability. Include regressions. Pending CI and inconclusive results are not passes.

Use short paragraphs for the first three sections and concise bullets for the last two. Start each bullet with a capital and end it with a period. Use tables or code blocks when they clarify the evidence. No `## Summary` or proposed test plan. End with `Closes #<n>.` only when the PR resolves that issue.

## Phases

0. **Ready?** Gates green in the candidate tree; `yanet-review` APPROVED exists for this exact content. If not, do that first. Before the first push, audit the diff as its reviewer — these are the recurring automated-review findings, and each is cheaper to catch here:
   - Comments state invariants the code cannot: no internal identifiers in prose, no rejected alternatives; a doc block still documents its own symbol after insertions — with the exceptions `.agents/conventions/comments.md` allows (a doc comment opening with its own symbol, genuine cross-references, contract identifiers).
   - Tests match the form their language requires (`.agents/conventions/tests.md` — Go needs both the structured name and its doc comment) and claim exactly what is asserted, not the setup. For a behaviour change, the new test must fail with the production code reverted and the test kept.
   - Index, hash or capacity arithmetic is exercised at the boundaries it can actually reach: a probing ring covers a non-power-of-two modulus, the wraparound and the overflow edge, and an input rejected up front has its rejection tested — unreachable boundaries are not invented.
   - Cross-cutting: a change crossing the dataplane–plugin boundary bumps `YANET_MODULE_ABI_VERSION`, which the ready magic carries — one module's private config struct does not cross it; a changed struct embedded in the `dp_config`/`cp_config` shared zone without an ABI bump bumps `DP_CONFIG_READY_LAYOUT`, the magic's low 16 bits.
   - Lifetime and reclamation: walk the error, destroy and failed-`try_lock` paths, not the happy one — a deferred sweep dropped there leaks permanently; refcount zero-transitions need release/acquire ordering; no dereference of owner/name storage in the window before the lock is taken.
   - Renames reach every consumer in every language. Search for the old name in generated code, CLI help, the web UI and doc comments. For FlatBuffers schema changes, check dynamic RPC paths and access policies too. Mark breaking changes with `!` and explain the migration.
   - Full walkthrough with the failure scenarios behind these bullets: `.agents/skills/yanet-review/references/recurring-findings.md`.
1. **Branch.** `git fetch origin main`; worktree: `git worktree add .claude/worktrees/<name> -b <type>/<scope>-<what> origin/main`; primary (waiver only, clean, on main): `git switch -c <branch> origin/main`. Shell-safe names, no parentheses.
2. **Transfer & stage.** Bring the approved files over (`git diff <base>..<work-branch> -- <paths> | git apply --index`, or `git add` in place); confirm `git diff --cached --stat` equals the manifest.
3. **Commit.** Conventional subject, high-level body, no footers; `make lint-commit` must pass (the `commit-msg` hook runs it).
4. **Push & PR.** `git push -u origin <branch>`. Pass the [PR description](#pr-description) as Markdown on stdin to `gh pr create --title "<subject>" --body-file -` (add `--draft` if the user asked). Pushes touching `.github/workflows/` need the git token's `workflow` scope — ask the user if refused.
5. **CI & review.** `gh pr checks <n> --watch`; on a failure attributable to the change → fix, gates, re-review, `git commit --amend` or a fixup, force-with-lease; on a flake → compare the same workflow on latest `origin/main` runs, then `gh run rerun <id> --failed`. Read every review thread (`gh api repos/{owner}/{repo}/pulls/<n>/comments`, `gh pr view --comments`) and PR-level review; Codex may post findings as an issue comment with no review. Fix or answer each; after any push to a reviewed PR post `@codex review`; resolve addressed threads (`gh api graphql` `resolveReviewThread`).
6. **Merge** (only if authorized). Check the `needs-architect` label on every issue the body names (`gh issue view <n> --json labels`, both repos). Single commit → `gh pr merge <n> --squash`; deliberately structured multi-commit → `--rebase`; review fixups → `--squash --subject "<type>(<scope>): <title> (#n)" --body ""` (never GitHub's default squash body). Blocked by a ruleset → `--admin` only after an explicit administrator request, with the same strategy, and say why. Behind main → rebase (never merge main in), gates, re-review, force-with-lease, back to 5.
7. **Cleanup.** After `MERGED`: `git worktree remove <path>`, `git branch -D <branch>` (squash/rebase leaves it unmerged locally), `git push origin --delete <branch>` if GitHub did not; update the primary `main` only if it is clean and on `main`.

## Report

PR number(s) and state, findings addressed, flakes rerun, any `needs-architect` block, anything left for the user.
