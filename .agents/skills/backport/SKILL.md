---
name: backport
description: >-
  Backport a fix merged into main onto a release line and cut its patch
  release: check eligibility, cherry-pick with provenance into a pull request
  that targets release/X.Y, then bump the line, wait for a human approval,
  merge and push an annotated vX.Y.Z tag whose message becomes the GitHub
  Release notes. Use when the user asks to backport or hotfix a released
  version ("backport #N to 0.5", "make a 0.5.1", "выпусти хотфикс на 0.5").
---

# backport

A line that runs in production takes a fix without the changes `main` has accumulated since the line's release. `scripts/backport.sh` (next to this file, run it from the repository root or a worktree; Codex prefixes its commands with `WORKTREES=.agent-state/worktrees`) does every deterministic step; you choose the lines with the user, resolve conflicts, write the release notes and drive git and `gh`. Needs `git` 2.40+, `gh` and `jq`; a release also needs what `bump-version` needs.

## Rules

- **`main` first.** A backport starts from a fix already merged into `main`, so the next release cannot regress. Nothing is fixed on a line alone: a commit that `lines` reports as missing from `main` is forward-ported before the line releases again, and a backport it reports as reverted on `main` is reverted on the line too.
- **What qualifies.** One squash-merged `fix` for behavior the line ships, with the test that pins it. Features, refactors, dependency bumps that only silence a scanner and fixes of off-by-default features stay on `main`. `check` stops on anything but a `fix`; only the user lifts that stop, with `--any-class` on `pick` and on `next`. A breaking change is never backported.
- **Which lines.** The newest line and every line the user says runs in production, newest first. A line that takes no backport gets the reason in a comment on the original pull request.
- **Provenance.** The fix is cherry-picked with `-x` and the squash merge keeps the original subject and the `cherry picked from` line. A line holds patches identical to those of `main` and version bumps, nothing else. A backport that had to deviate states how, in its pull request.
- **Human gates.** The lines at triage, a human approval of every pull request (the release-branch ruleset asks for one) and the final notes before the tag. No `--admin`.
- **Only origin counts. Tags are immutable.** Lines, tags and releases are read from origin, a line deleted there is refused, and nothing is tagged before `next` ran on the line and the user approved the notes.

## backport.sh

| Command | Does |
|---|---|
| `lines` | For every `release/X.Y` on origin, `release/alpha` left out: `tip=`, `released=` (the highest tag the line holds), `published=`, `unreleased=` (commits after that tag), `open_prs=`, then `not_on_main=` with one `not_on_main_commit=` line per commit of the line whose patch `main` lacks, `differs=` with `differs_commit=` per backport that had to deviate from a commit `main` holds, and `reverted_on_main=` with `reverted_on_main_commit=` per backport with an origin whose change `main` no longer holds, reverted or rewritten since, `merges=`, the merge commits of the line, where only squash and rebase merges belong, and `bumps=` with `bump_commit=` per commit labelled as a version bump or as the revert of one that changes version files only; `next` verifies those against `bump-version`. A change counts as held by `main` only while some commit of `main` made the same change, path for path with the same content before and after, and every path it touches still shows it at the tip of `main`: a path back to what it was, or gone, means `main` does not hold it; a path that moved on counts as showing it, so a fix `main` has rewritten on the same lines since counts as held, a release line being older than `main`. A cherry-pick origin counts only when its commit carries the subject of the commit that names it |
| `check <PR> [line…]` | For a pull request merged into `main`: `pr=`, `sha=`, `subject=`, `class=`, `size=`, then `state=` per line (all by default): `present` (the line holds the commit and still shows its change, so one it inherited and reverted alone does not count), `already` (the line holds the change), `identical` (applies cleanly and changes exactly what the patch of `main` changes, path for path), `differs` (applies cleanly onto other context) or `conflicts`, a tab and the paths |
| `pick [--any-class] <PR> <line>` | Worktree `$WORKTREES/backport-<PR>-<X.Y>` (default `.claude/worktrees`) on branch `backport/<PR>-to-release-<X.Y>` from `origin/<line>` with the fix cherry-picked; prints `worktree=`, `branch=` and `patch=identical` or `differs` |
| `next [--any-class] <line>` | Report for the next patch of the line: `base=`, `base_sha=`, `target_sha=`, `version=`, `published=` (the previous release is out of draft, as preflight requires), the phase (`prepare`, `pr` with `pr=`, or `tag` with `commit=`, `pr=` and `after_bump=` when something merged after the bump), then one `<class>\t<sha>\t<subject>` line per commit of the patch. In `pr` and `tag` the bump is verified against `bump-version`: one commit that adds one changelog entry and, applied onto the tip of the line, gives exactly the tree `bump.sh apply` produces there. A merged bump that was reverted leaves the line in `prepare`, until the revert is reverted in turn, which makes the bump pending again. A change the line reverted within the patch, and did not restore there, is listed as class `reverted`: it is neither released nor judged, a revert above the bump belongs to the next patch, and a revert counts by the tree of the patch, not by its message, so one that left part of its target in place does not. A revert of a change the release already shipped is class `revert`, a change of its own, and a reapply of one the release took away before it shipped counts as the change it names, a fix or a feature. Every change the patch releases is a patch of `main`, by content or by the commit its cherry-pick names |

`check` and `pick` exit 3 when the pull request is not one commit squash-merged into `main` or was reverted there, 4 when it is no `fix` (`pick --any-class` carries the class the user chose; a breaking change always stops) and 5 when the line already holds it (`check`: every line); `pick` exits 6 when the cherry-pick conflicts. `next --any-class` is the word of the user for the whole patch: a feature, the revert of one or a performance change passes the policy and every commit counts as user-facing. Without it, `next` exits 3 when nothing is on the line since its release, 4 when nothing user-facing is and 5 when the patch holds a feature, the revert of one, a performance change or a breaking change, a change labelled as a version bump, or as the revert of one, that is not what `bump-version` produces, a revert of the release the patch follows that nothing applies again, a change the patch releases that `main` does not hold now, whatever its class, or a merge commit in the patch, which hides what it brought in. In the tag phase it fails while the previous release is not published, which the preflight would refuse; `pr` and `tag` fail on anything but the version bump itself, and `next` on a next patch outside the version grammar of the release workflow (components of up to nine digits). The report is printed in every case; 1 is an error and 2 a usage error.

## Phases

### Triage

1. `backport.sh lines`, then `backport.sh check <PR>`. On 3 stop; on 4 stop unless the user named this change as the one to backport, then carry it with `pick --any-class`.
2. Ask through AskUserQuestion: the fix, the lines it applies to and those already holding it. Offer the lines the user named and the newest first, then cancel.
3. Comment the reason on the original pull request for every line in production that takes no backport.

### Backport

Per line, newest line first.

1. `backport.sh pick [--any-class] <PR> <line>`, with the flag whenever triage carried the change against the class stop. On 6, resolve in the printed worktree with the smallest change that carries the fix: `git add <paths>`, then `GIT_EDITOR=true git cherry-pick --continue`.
2. On `patch=differs`, and after every resolution, compare `git diff HEAD^` of the worktree with `gh pr diff <PR>` and write down each deviation.
3. Push and open the pull request with `--base <line> --label backport`, the title `subject=` and a body of bullets: `- Backport of #<PR> to `<line>`.`, what the fix repairs for people who run YANET, and either `- Applies unchanged.` or the deviations. Tell the user it needs a human approval.
4. Wait until `gh pr view <n> --json reviewDecision,state,headRefOid` reports `APPROVED`, `gh api --paginate repos/{owner}/{repo}/pulls/<n>/reviews` holds an `APPROVED` review whose `commit_id` is that `headRefOid` and whose `user.type` is `User`, so an approval of a bot or an application is no approval, and `gh pr checks <n>` exits 0, and record with it the tip of the line it was approved against: `git ls-remote origin refs/heads/<line>`. Poll in the background every few minutes, never merge on a stale read: a push after an approval leaves the approval behind. A review fix amends the pick, so the pull request stays one commit.
5. Read the three values and the tip of the line once more right before the merge. Merge only while the head is still the verified one and the line still stands at the recorded tip, so that the commit keeps its provenance: `gh pr merge <n> --squash --match-head-commit <headRefOid> --subject "<subject>" --body "$(git -C <worktree> log -1 --format=%b)"`. When the line moved, the pull request was approved against a base nobody reviewed: run `check <PR> <line>` again, compare `git diff` of the pull request with the deviations written down, and have the user approve the new base before the merge. Wait until `gh pr view <n> --json state` reports `MERGED` before the cleanup, then remove the worktree and the local and remote branches.

### Release

1. `backport.sh next [--any-class] <line>` and continue from the phase it prints: with the flag for every run when the backport needed it, since the stop it lifts holds for the release as a whole.
2. **prepare.** Write the notes draft (see Release notes) from the report. `git worktree add .claude/worktrees/release-vX.Y.Z -b chore/release-vX.Y.Z origin/<line>` (`.agent-state/worktrees/release-vX.Y.Z` under Codex), then in that worktree `bump.sh apply X.Y.Z`, with the `bump.sh` of `bump-version` from your checkout (a line older than that skill has none): every binary reports the version of its tree. `git status --short` must list only the version files; stage them by name. Commit `chore(release): bump version to X.Y.Z`, push, `gh pr create --base <line> --title "<subject>" --body-file <file>`:

   ```markdown
   - Bump all component versions to X.Y.Z.

   <!-- release-notes -->
   ...notes...
   <!-- /release-notes -->
   ```

   Tell the user it needs a human approval.
3. **pr.** `next` accepted the request, known among the open requests of the line by its whole title, as the version bump itself: one commit whose new changelog entry carries a maintainer line with its date and that, applied onto the tip of the line, equals what `bump-version` produces. When the line moved under it and `next` rejects it, open a new request from the tip and close the old one. Pass the flag to every later `next` as well. Wait for the approval of the verified head and the green checks as above, with the tip of the line it was approved against. Run `next` again before the merge: commits merged into the line since the draft join the notes with `gh pr edit <n> --body-file …`, . When the line moved since the approval, the request is approved against a base nobody reviewed: update it from the new tip as above and wait for a new approval. Merge only while the head is still the verified one, with `gh pr merge <n> --squash --match-head-commit <headRefOid> --subject "chore(release): bump version to X.Y.Z (#<n>)" --body ""`. No `--admin`. Wait until `gh pr view <n> --json state` reports `MERGED` before anything else is done on the line.
4. **tag.** Run `next` again: it prints `commit=` to tag, never the tip, because commits after the bump (`after_bump=`) wait for the next patch. For a patch that touches the dataplane, the shared memory or the upgrade path, run **Release Candidate** on the line first (`docs/releasing.md`) and validate its images, because a tag never moves. The candidate builds the tip of the line, so it stands for the tag only while `target_sha` is `commit=`; with `after_bump=` set there is no candidate for the tag, and the user chooses between tagging without one and holding the release. Complete the notes, show them through AskUserQuestion (preview) and offer: push the tag, edit the notes first, or stop. After the approval, and right before the tag, run `next <line>` once more: a tag is immutable, so push it only while the report still says `phase=tag`, the same `version=` and the same `commit=`. On any other phase, a different commit or a failure, go back to the phase it prints and show the user what changed. Then tag:

   ```bash
   git tag -a --cleanup=verbatim -F <notes> vX.Y.Z <commit> && git push origin refs/tags/vX.Y.Z
   ```

   A local `vX.Y.Z` left from an earlier attempt blocks `git tag`, so `git tag -d vX.Y.Z` first; if the push is refused, `git tag -d vX.Y.Z` again. The push starts **Publish Release**: poll `gh run list --workflow release.yml --event push --branch vX.Y.Z --json databaseId,headSha,headBranch --jq '.[] | select(.headBranch == "vX.Y.Z" and .headSha == "<commit>") | .databaseId'` until it prints one run id, The list holds the runs of the tag only, so runs of other tags pushed later cannot push it out of the window. then `gh run watch <id> --exit-status`. On failure point to "Patches and retries" in `docs/releasing.md`.
5. Remove the release worktree and the local branch. Comment `Backported to <line> in #<n>, released as vX.Y.Z.` on every backported pull request.

## Release notes

Written for people who run YANET, from the report of `next`. Sections in this order, empty ones omitted: `## Features` (class `feat`, one the user chose to carry), `## Fixes` (class `fix`), `## Reverted changes` (class `revert`), `## Performance` (class `perf`). Internal, bump and reverted commits stay out. One bullet per fix, a sentence ending with a period and followed by its pull request link, e.g. `(#2705)`; read the pull request whenever the subject alone does not say what changes for them. No conventional-commit prefixes and no authors; a patch with none user-facing says `No user-facing changes.` Last line: `**Full changelog**: https://github.com/yanet-platform/yanet2/compare/vX.Y.(Z-1)...vX.Y.Z`.

## Setup

The backport pull requests carry the label `backport`, which an administrator creates once: `gh label create backport --description "Backport of a fix onto a release line" --color "0e8a16"`.

## Report

The phase reached, each line with its pull requests, the tag, the Publish Release run and release URL, and anything left for the user.
