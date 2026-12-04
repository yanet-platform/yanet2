#!/bin/bash
# Tests the backport helper on a temporary repository.
set -euo pipefail

export LC_ALL=C

script=$(cd -- "$(dirname -- "$0")" && pwd -P)/backport.sh
# The bump helper makes the valid bumps, as the skill does.
bump_tool=$(cd -- "$(dirname -- "$script")/../../bump-version/scripts" && pwd -P)/bump.sh
test_root=$(mktemp -d)
trap 'rm -rf "$test_root"' EXIT

fail() {
	echo "backport helper test failed: $*" >&2
	exit 1
}

# A gh stand-in that answers from files, and refuses a capped listing: the
# helper asks for each record on its own.
#
# Under the data directory, pr-<n>.json holds what a pull request view returns
# and release-<tag> "false" for a published release or "true" for a draft; a
# missing release file is no release. open-branches holds the base branch of
# every open pull request and bump-prs every open bump request, one per line
# as number, title and base separated by tabs.
mkdir -p "$test_root/bin" "$test_root/data"
cat >"$test_root/bin/gh" <<'GH'
#!/bin/bash
set -euo pipefail

# Prints the filter a gh call carries after its --jq option.
program_of() {
	local previous=""
	while (($#)); do
		[[ $previous == --jq ]] && { printf '%s\n' "$1"; return 0; }
		previous=$1
		shift
	done
	return 1
}

case $1 in
	pr)
		# Only one request is asked for by its number.
		[[ $2 == view ]] || { echo "gh stand-in: a listing of requests" >&2; exit 2; }
		cat "$DATA/pr-$3.json"
		;;
	release)
		case $2 in
			list) echo "gh stand-in: a capped listing of all releases" >&2; exit 2 ;;
			view) [[ -f $DATA/release-$3 ]] || exit 1; cat "$DATA/release-$3" ;;
		esac
		;;
	repo) echo '{"nameWithOwner":"example/yanet2"}' ;;
	api)
		[[ $* == *" search/issues "* || $* == *"/pulls?"* ]] || exit 2
		line=$(sed -n 's/.*base[:=]\(release\/[0-9.]*\).*/\1/p' <<<"$*")
		[[ -n $line ]] || exit 2
		# The line is read from the call; the answer is JSON, shaped as the
		# API shapes it, with the filter of the call applied as gh does.
		program=$(program_of "$@")
		if [[ $* == *" repos/"*"/pulls?"* ]]; then
			# The bump request is looked for in a listing read to its last page.
			[[ $* == *" --paginate "* ]] || { echo "gh stand-in: the listing stops at a page" >&2; exit 2; }
			[[ $* == *"state=open&base=$line&"* ]] || { echo "gh stand-in: the listing is not of the open requests of the line" >&2; exit 2; }
			items='[]'
			[[ -f $DATA/bump-prs ]] && items=$(jq -R -s --arg line "$line" 'split("\n") |
				map(select(length > 0) | split("\t") | select(.[2] == $line) | {number: .[0], title: .[1]})' "$DATA/bump-prs")
			jq -r "$program" <<<"$items"
		elif [[ $* == *" in:title "* ]]; then
			echo "gh stand-in: a search for the bump request" >&2
			exit 2
		else
			# The count of the open requests of a line comes from the same file
			# as their bases.
			count=0
			[[ -f $DATA/open-branches ]] && count=$(grep -Fx -c "$line" "$DATA/open-branches" || true)
			printf '{"total_count": %s, "items": []}\n' "$count" | jq -r "$program"
		fi
		;;
	*) exit 2 ;;
esac
GH
chmod +x "$test_root/bin/gh"
export PATH="$test_root/bin:$PATH" DATA="$test_root/data"
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.com
export GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.com
export WORKTREES=worktrees

git init -q --bare -b main "$test_root/origin.git"
git clone -q "$test_root/origin.git" "$test_root/work" 2>/dev/null
cd "$test_root/work"
git switch -q -c main
git config user.name test
git config user.email test@example.com

# Runs the helper like an agent does.
#
# The report, the diagnostics and the exit status are kept for the checks.
run() {
	status=0
	out=$(bash "$script" "$@" 2>"$test_root/err") || status=$?
	err=$(cat "$test_root/err")
}

expect_exit() {
	[[ $status -eq $2 ]] || fail "$1: expected exit $2, got $status: $err"
}

# A failure, exit status 1, with a diagnostic.
#
# The name of the check comes first, the expected diagnostic second.
expect_fail() {
	expect_stop "$1" 1 "$2"
}

# A report that ends with a given exit status and a given diagnostic.
#
# The name of the check comes first, then the status, then the text.
expect_stop() {
	[[ $status -eq $2 && $err == *"$3"* ]] || fail "$1: expected exit $2 with '$3', got exit $status: $err"
}

# The expected line must be one whole line of the report.
expect_out() {
	grep -Fxq -- "$2" <<<"$out" || fail "$1: missing '$2' in:"$'\n'"$out"
}

expect_not_out() {
	grep -Fq -- "$2" <<<"$out" && fail "$1: unexpected '$2' in:"$'\n'"$out"
	return 0
}

# Prints the block of one release line from the report of the last overview.
block() {
	awk -v line="line=$1" '$0 == line { on = 1; print; next } on && /^line=/ { exit } on { print }' <<<"$out"
}

expect_block() {
	grep -Fxq -- "$2" <<<"$(block "$1")" || fail "lines, $1: missing '$2' in:"$'\n'"$out"
}

commit() {
	git commit -q --allow-empty -m "$1"
}

# Writes a file with the given lines and commits it.
edit() {
	local path=$1 subject=$2
	shift 2
	mkdir -p "$(dirname "$path")"
	printf '%s\n' "$@" >"$path"
	git add "$path"
	git commit -q -m "$subject"
}

# Writes the files a version bump sets, all at one version, and stages them.
write_versions() {
	mkdir -p web debian cli
	printf "project('yanet2', 'c',\n  version: '%s',\n)\n" "$1" >meson.build
	printf '[package]\nname = "cli"\nversion = "%s"\n' "$1" >cli/Cargo.toml
	printf '{\n    "name": "web",\n    "version": "%s"\n}\n' "$1" >web/package.json
	printf '{\n  "name": "root",\n  "packages": {\n        "web": {\n            "version": "%s"\n        }\n  }\n}\n' "$1" >package-lock.json
	printf 'yanet2 (%s) unstable; urgency=medium\n\n  * Release %s.\n\n' "$1" "$1" >debian/changelog
	git add meson.build cli/Cargo.toml web/package.json package-lock.json debian/changelog
}

# Sets every component version of the working tree to one version with the bump helper
# and stages what it changed.
bump_with_tool() {
	bash "$bump_tool" apply "$1" >/dev/null
	git add -u
}

# Tags a given commit with the tag of its name, annotated, and publishes the
# release.
release_tag() {
	git tag -a -m "$2" "$2" "$1"
	git push -q origin "refs/tags/$2"
	echo false >"$DATA/release-$2"
	echo "$2" >>"$DATA/releases"
}

# Records what gh answers for one pull request: its state, its base branch,
# the commit it was merged as and the subjects of its commits.
pr_fixture() {
	local number=$1 base=$2 sha=$3 state=$4
	shift 4
	jq -n --args --arg state "$state" --arg base "$base" --arg sha "$sha" \
		'{state: $state, baseRefName: $base, mergeCommit: {oid: $sha}, commits: [$ARGS.positional[] | {messageHeadline: .}]}' \
		"$@" >"$DATA/pr-$number.json"
}

# Records one pull request as the open bump request of a version on a line.
bump_fixture() {
	printf '%s\tchore(release): bump version to %s\t%s\n' "$1" "$2" "${3:-release/1.20}" >"$DATA/bump-prs"
}

# Commits on a release line through its local branch and pushes the line.
#
# The caller is on main with a clean tree; the line is followed by an edit.
on_line() {
	local line=$1
	shift
	git switch -q -C "l$line" "origin/release/$line"
	edit "$@"
	git push -q origin "HEAD:refs/heads/release/$line"
	git switch -q main
}

# Carries a commit of main onto a release line as a backport with provenance.
cherry_pick_onto() {
	git switch -q -C "l$1" "origin/release/$1"
	git cherry-pick -x "$2" >/dev/null
	git push -q origin "HEAD:refs/heads/release/$1"
	git switch -q main
}

# Reverts a commit, by default the tip, on a release line and pushes the line.
revert_on_line() {
	git switch -q -C "l$1" "origin/release/$1"
	git revert --no-edit "${2:-HEAD}" >/dev/null
	git push -q origin "HEAD:refs/heads/release/$1"
	git switch -q main
}

# Opens a release line at the tip of main and publishes its release.
open_released_line() {
	git push -q origin "main:refs/heads/release/$1"
	git fetch -q origin
	release_tag "$(git rev-parse "origin/release/$1")" "v$1.0"
}

# Opens a release line at the tip of main.
open_line() {
	git push -q origin "main:refs/heads/release/$1"
	git fetch -q origin
}

worktree_of() {
	sed -n 's/^worktree=//p' <<<"$out"
}

# A bump request made of the commits on the current branch, which starts from
# the tip of a line; the caller ends on main.
bump_request() {
	git push -q origin "HEAD:refs/pull/$1/head"
	git switch -q main
	bump_fixture "$1" 1.20.1
}

write_versions 1.2.0
printf 'one\ntwo\nthree\n' >a.txt
printf 'alpha\nbeta\ngamma\ndelta\nepsilon\nzeta\neta\n' >b.txt
git add a.txt b.txt
commit initial

# A topic merged with a merge commit, as main held before merges were restricted.
git switch -q -c topic
edit t.txt "feat(t): a topic" x
topic_commit=$(git rev-parse HEAD)
git switch -q main
git merge -q --no-ff -m "feat(t): merge the topic" topic
merge_commit=$(git rev-parse HEAD)
git branch -q -d topic

commit "chore(release): bump version to 1.2.0"
git push -q -u origin main
release_tag HEAD v1.2.0
open_line 1.2
open_line alpha

# Nothing to backport yet.
run lines
expect_exit "lines" 0
expect_block release/1.2 "released=v1.2.0"
expect_block release/1.2 "published=true"
expect_block release/1.2 "unreleased=0"
expect_block release/1.2 "not_on_main=0"
expect_block release/1.2 "differs=0"
expect_block release/1.2 "reverted_on_main=0"
expect_block release/1.2 "merges=0"
expect_block release/1.2 "bumps=0"
expect_not_out "lines" "line=release/alpha"
run next release/1.2
expect_stop "next of a released line" 3 "nothing on release/1.2 since v1.2.0"

# A fix on main lands on the line unchanged.
edit a.txt "fix(a): repair the parser (#7)" one deux three
fix_parser=$(git rev-parse HEAD)
git push -q origin main
pr_fixture 7 main "$fix_parser" MERGED "fix(a): repair the parser"
run check 7
expect_exit "check of a fix" 0
expect_out "check of a fix" "class=fix"
expect_out "check of a fix" "size=1 files, +1 -1"
expect_out "check of a fix" "line=release/1.2"$'\t'"state=identical"

run pick 7 release/1.2
expect_exit "pick" 0
expect_out "pick" "patch=identical"
expect_out "pick" "branch=backport/7-to-release-1.2"
worktree=$(worktree_of)
[[ $(git -C "$worktree" branch --show-current) == backport/7-to-release-1.2 ]] || fail "pick: wrong branch"
[[ $(git -C "$worktree" log -1 --format=%s) == "fix(a): repair the parser (#7)" ]] || fail "pick: subject"
grep -q "(cherry picked from commit $fix_parser)" < <(git -C "$worktree" log -1 --format=%b) ||
	fail "pick: the cherry-pick origin is missing"
[[ -z $(git -C "$worktree" status --porcelain) ]] || fail "pick: a clean pick left changes behind"

# The pick merged into the line is unreleased and still a patch of main.
parser_on_line=$(git -C "$worktree" rev-parse HEAD)
git -C "$worktree" push -q origin "HEAD:refs/heads/release/1.2"
git worktree remove --force "$worktree"
run lines
expect_block release/1.2 "unreleased=1"
expect_block release/1.2 "not_on_main=0"
run next release/1.2
expect_exit "next of a line with a fix" 0
expect_out "next of a line with a fix" "base=v1.2.0"
expect_out "next of a line with a fix" "version=1.2.1"
expect_out "next of a line with a fix" "phase=prepare"
expect_out "next of a line with a fix" "fix"$'\t'"$(git rev-parse origin/release/1.2)"$'\t'"fix(a): repair the parser (#7)"
run check 7
expect_exit "check of a backported fix" 5
expect_out "check of a backported fix" "line=release/1.2"$'\t'"state=already"

# A line that already holds the commit.
open_line 1.3
git switch -q -C l1.3 origin/release/1.3
bump_with_tool 1.3.0
commit "chore(release): bump version to 1.3.0 (#5)"
git push -q origin "HEAD:refs/heads/release/1.3"
git switch -q main
release_tag "$(git rev-parse origin/release/1.3)" v1.3.0
git fetch -q origin
run check 7 release/1.3
expect_exit "check on a line holding the commit" 5
expect_out "check on a line holding the commit" "line=release/1.3"$'\t'"state=present"
run pick 7 release/1.3
expect_stop "pick onto a line holding the commit" 5 "already on release/1.3"

# A fix that conflicts with the line.
on_line 1.2 a.txt "fix(a): repair it on the line only" eins deux three
line_only_a=$(git rev-parse origin/release/1.2)
edit a.txt "fix(a): rewrite the parser (#8)" uno deux three
git push -q origin main
pr_fixture 8 main "$(git rev-parse HEAD)" MERGED "fix(a): rewrite the parser"
run check 8 release/1.2
expect_exit "check of a conflicting fix" 0
expect_out "check of a conflicting fix" "line=release/1.2"$'\t'"state=conflicts"$'\t'"a.txt"
run pick 8 release/1.2
expect_stop "pick of a conflicting fix" 6 "conflicts; resolve it in the worktree"
worktree=$(worktree_of)
grep -q "^UU a.txt$" < <(git -C "$worktree" status --porcelain) || fail "pick: the conflict is not left in the worktree"
printf 'uno\ndeux\nthree\n' >"$worktree/a.txt"
git -C "$worktree" add a.txt
GIT_EDITOR=true git -C "$worktree" cherry-pick --continue >/dev/null
[[ $(git -C "$worktree" log -1 --format=%s) == "fix(a): rewrite the parser (#8)" ]] || fail "pick: the continued pick lost the subject"
git worktree remove --force "$worktree"
git branch -q -D backport/8-to-release-1.2
# The change made on the line alone is undone there.
revert_on_line 1.2
revert_of_a=$(git rev-parse origin/release/1.2)

# A fix that applies, but onto other context: the line changed a line within
# the context of the fix, two lines away from its own change.
on_line 1.2 b.txt "fix(b): loud header on the line" ALPHA beta gamma delta epsilon zeta eta
line_only_b=$(git rev-parse origin/release/1.2)
edit b.txt "fix(b): repair the writer (#9)" alpha beta gamma DELTA epsilon zeta eta
writer_on_main=$(git rev-parse HEAD)
git push -q origin main
pr_fixture 9 main "$writer_on_main" MERGED "fix(b): repair the writer"
run check 9 release/1.2
expect_exit "check of a fix with other context" 0
expect_out "check of a fix with other context" "line=release/1.2"$'\t'"state=differs"
run pick 9 release/1.2
expect_exit "pick with other context" 0
expect_out "pick with other context" "patch=differs"
# A backport that had to deviate keeps its provenance and is no change main lacks.
worktree=$(worktree_of)
git -C "$worktree" push -q origin "HEAD:refs/heads/release/1.2"
git worktree remove --force "$worktree"
deviating_commit=$(git rev-parse origin/release/1.2)
revert_on_line 1.2 "$line_only_b"
revert_of_b=$(git rev-parse origin/release/1.2)

# A change on the line that main lacks is reported by the audit, and a backport
# that had to deviate is told apart from one.
run lines
expect_block release/1.2 "unreleased=6"
expect_block release/1.2 "not_on_main=4"
expect_block release/1.2 "differs=1"
expect_out "lines" "not_on_main_commit=$line_only_a fix(a): repair it on the line only"
expect_out "lines" "not_on_main_commit=$revert_of_a Revert \"fix(a): repair it on the line only\""
expect_out "lines" "not_on_main_commit=$line_only_b fix(b): loud header on the line"
expect_out "lines" "not_on_main_commit=$revert_of_b Revert \"fix(b): loud header on the line\""
expect_out "lines" "differs_commit=$deviating_commit fix(b): repair the writer (#9)"
# A change the line reverted is undone, one made on the line alone lacks on
# main, and a backport that had to deviate is held through its origin.
run next release/1.2
expect_exit "next of a line with undone and line-alone changes" 0
expect_out "next of a line with undone and line-alone changes" "internal"$'\t'"$revert_of_a"$'\t''Revert "fix(a): repair it on the line only"'
expect_out "next of a line with undone and line-alone changes" $'\t'"main=lacks"
expect_out "next of a line with undone and line-alone changes" "reverted"$'\t'"$line_only_a"$'\t''fix(a): repair it on the line only'
expect_out "next of a line with undone and line-alone changes" $'\t'"undone=yes main=lacks"
expect_out "next of a line with undone and line-alone changes" "internal"$'\t'"$revert_of_b"$'\t''Revert "fix(b): loud header on the line"'
expect_out "next of a line with undone and line-alone changes" $'\t'"main=lacks"
expect_out "next of a line with undone and line-alone changes" "fix"$'\t'"$deviating_commit"$'\t''fix(b): repair the writer (#9)'
expect_out "next of a line with undone and line-alone changes" $'\t'"main=held-through-origin origin=$writer_on_main"
expect_out "next of a line with undone and line-alone changes" "reverted"$'\t'"$line_only_b"$'\t''fix(b): loud header on the line'
expect_out "next of a line with undone and line-alone changes" $'\t'"undone=yes main=lacks"

# Only a fix merged into main as one commit is backported.
edit a.txt "feat(a): add a mode (#10)" one two three four
git push -q origin main
pr_fixture 10 main "$(git rev-parse HEAD)" MERGED "feat(a): add a mode"
run check 10
run pick 10 release/1.2
pr_fixture 11 main "$(git rev-parse HEAD)" OPEN "feat(a): add a mode"
run check 11
expect_stop "check of an open pull request" 3 "is OPEN into main"
pr_fixture 12 release/1.2 "$(git rev-parse main)" MERGED "feat(a): add a mode"
run check 12
expect_stop "check of a pull request into a line" 3 "is MERGED into release/1.2"
pr_fixture 16 main "$(git rev-parse backport/7-to-release-1.2)" MERGED "fix(a): repair the parser"
run check 16
expect_stop "check of a commit outside main" 3 "not squash-merged into main"
pr_fixture 17 main "$merge_commit" MERGED "feat(t): a topic"
run check 17

# A series rebased onto main keeps its commits below the last one, each with
# its original author and time: the last one carries only part of the change.
git switch -q -c series13
GIT_AUTHOR_DATE="2024-01-01T00:00:00 +0000" edit c1.txt "fix(c): prepare the series" one
GIT_AUTHOR_DATE="2024-01-02T00:00:00 +0000" edit c.txt "fix(c): finish the series" done
git push -q origin "HEAD:refs/pull/13/head"
series=$(git rev-parse HEAD)
git switch -q main
# The rebase writes the commits anew, as a committer other than the author does.
GIT_COMMITTER_DATE="2024-06-01T00:00:00 +0000" git cherry-pick "$series~1" >/dev/null
GIT_COMMITTER_DATE="2024-06-01T00:00:01 +0000" git cherry-pick "$series" >/dev/null
git push -q origin main
git branch -q -D series13
pr_fixture 13 main "$(git rev-parse HEAD)" MERGED "fix(c): prepare the series" "fix(c): finish the series"
run check 13 release/1.2
expect_stop "check of a merged series" 3 "merged as a series"

# A squash of several commits is one new commit, whatever the subjects of the
# commits below it on main.
git switch -q -c squash14
GIT_AUTHOR_DATE="2024-02-01T00:00:00 +0000" edit d.txt "fix(c): finish the series" one
GIT_AUTHOR_DATE="2024-02-02T00:00:00 +0000" edit d.txt "fix(d): squashed" done
git push -q origin "HEAD:refs/pull/14/head"
git switch -q main
edit d.txt "fix(d): squashed (#14)" done
git push -q origin main
git branch -q -D squash14
pr_fixture 14 main "$(git rev-parse HEAD)" MERGED "fix(c): finish the series" "fix(d): squashed"
run check 14 release/1.2
expect_exit "check of a squash of several commits" 0
expect_out "check of a squash of several commits" "line=release/1.2"$'\t'"state=identical"

# A commit hook that refuses the commit is such a failure.
mkdir "$test_root/hooks"
printf '#!/bin/sh\nexit 1\n' >"$test_root/hooks/prepare-commit-msg"
chmod +x "$test_root/hooks/prepare-commit-msg"
git config core.hooksPath "$test_root/hooks"
run pick 14 release/1.3
git config --unset core.hooksPath
expect_stop "pick when no commit can be made" 1 "failed"
[[ -z $(git worktree list | grep backport-14) && -z $(git branch --list backport/14-to-release-1.3) ]] ||
	fail "pick: the failed pick left its worktree or branch"

# The release flow runs on a line that holds backports only.
open_released_line 1.20
edit x20.txt "fix(x20): the released fix" x
git push -q origin main
cherry_pick_onto 1.20 "$(git rev-parse HEAD)"
run next release/1.20
expect_exit "next of a line with a backport" 0
expect_out "next of a line with a backport" "base=v1.20.0"
expect_out "next of a line with a backport" "version=1.20.1"
expect_out "next of a line with a backport" "phase=prepare"

# It is checked against what the bump helper produces on the line: its head is
# what the squash merge puts on the line.
git switch -q -C b20 origin/release/1.20
bump_with_tool 1.20.1
commit "chore(release): bump version to 1.20.1 (#20)"
edit z.txt "fix(z): rode along" x
bump_request 20
run next release/1.20
expect_fail "next with a bump request of two commits" "pull request 20 is not one commit"

git switch -q -C b21 origin/release/1.20
bump_with_tool 1.20.1
printf 'uno\ndeux\nthree\n' >a.txt
git add a.txt
commit "chore(release): bump version to 1.20.1 (#21)"
bump_request 21
run next release/1.20
expect_fail "next with a bump request that changes more" "pull request 21 changes a.txt, which a version bump never touches"

git switch -q -C b22 origin/release/1.20
printf 'yanet2 (1.20.1) unstable; urgency=medium\n\n  * Release 1.20.1.\n\n -- Test <test@example.com>  Mon, 01 Jan 2024 00:00:00 +0000\n\n' |
	cat - debian/changelog >debian/changelog.new
mv debian/changelog.new debian/changelog
git add debian/changelog
commit "chore(release): bump version to 1.20.1 (#22)"
bump_request 22
run next release/1.20
expect_fail "next with a bump request that sets no version" "pull request 22 is not the version bump that bump-version produces"

git switch -q -C b24 origin/release/1.20
bump_with_tool 1.20.1
printf '# buildtype=release\n' >>meson.build
git add meson.build
commit "chore(release): bump version to 1.20.1 (#24)"
bump_request 24
run next release/1.20
expect_fail "next with a bump request that changes a build option" "pull request 24 is not the version bump that bump-version produces"

git switch -q -C b25 origin/release/1.20
bump_with_tool 1.20.1
git rm -q -f cli/Cargo.toml
commit "chore(release): bump version to 1.20.1 (#25)"
bump_request 25
run next release/1.20
expect_fail "next with a bump request that deletes a manifest" "pull request 25 is not the version bump that bump-version produces"

git switch -q -C b26 origin/release/1.20
bump_with_tool 1.20.1
printf '[dependencies]\nlog = "0.4"\n' >>cli/Cargo.toml
git add cli/Cargo.toml
commit "chore(release): bump version to 1.20.1 (#26)"
bump_request 26
run next release/1.20
expect_fail "next with a bump request that adds a dependency" "pull request 26 is not the version bump that bump-version produces"

git switch -q -C b29 origin/release/1.20
bump_with_tool 1.20.1
printf '\n -- Someone <someone@example.com>  Tue, 02 Jan 2024 00:00:00 +0000\n' >>debian/changelog
git add debian/changelog
commit "chore(release): bump version to 1.20.1 (#29)"
bump_request 29
run next release/1.20
expect_fail "next with a bump request that rewrites the changelog" "pull request 29 changes debian/changelog beyond the release entry"

git switch -q -C b32 origin/release/1.20
bump_with_tool 1.20.1
sed -i '5s/.*/ -- Someone <someone@example.com>  nonsense/' debian/changelog
git add debian/changelog
commit "chore(release): bump version to 1.20.1 (#32)"
bump_request 32
run next release/1.20
expect_fail "next with a bump request whose entry has no date" "pull request 32 has a malformed release entry"

git switch -q -C b15 origin/release/1.20
bump_with_tool 1.20.1
commit "chore(release): bump version to 1.20.1 (#15)"
git push -q origin "HEAD:refs/pull/15/head"
git switch -q main
# A request is known by its whole title, among the requests of the line.
printf '40\tdocs: explain chore(release): bump version to 1.20.1\trelease/1.20\n15\tchore(release): bump version to 1.20.1\trelease/1.20\n' >"$DATA/bump-prs"
run next release/1.20
expect_exit "next with an unrelated request of the line" 0
expect_out "next with an unrelated request of the line" "phase=pr"
expect_out "next with an unrelated request of the line" "pr=15"
printf '15\tchore(release): bump version to 1.20.1\trelease/1.20\n41\tchore(release): bump version to 1.20.1\trelease/1.20\n' >"$DATA/bump-prs"
run next release/1.20
expect_fail "next with two bump requests" "several bump requests are open"

bump_fixture 15 1.20.2
run next release/1.20
expect_fail "next with a bump request for another version" "bumps to 1.20.2, but the next patch of release/1.20 is v1.20.1"
bump_fixture 15 1.20.1 release/1.3
run next release/1.20
expect_out "next with a bump request on another line" "phase=prepare"

# A backport merged into the line after the request branched leaves the request
# valid: it is checked as applied onto the tip.
edit z9.txt "fix(z9): a late fix of its own" x
git push -q origin main
cherry_pick_onto 1.20 "$(git rev-parse HEAD)"
bump_fixture 15 1.20.1
run next release/1.20
expect_exit "next with a bump request behind another change" 0
expect_out "next with a bump request behind another change" "phase=pr"
expect_out "next with a bump request behind another change" "pr=15"

# A version file merged into the line after the request branched leaves the
# request short of it.
edit tools/Cargo.toml "build(tools): add a tool crate" '[package]' 'name = "tools"' 'version = "1.2.0"'
git push -q origin main
cherry_pick_onto 1.20 "$(git rev-parse HEAD)"
run next release/1.20
expect_fail "next with a bump request older than the line" "pull request 15 is not the version bump that bump-version produces"
[[ $err == *tools/Cargo.toml* ]] || fail "next with a stale bump request: the manifest is not named: $err"

git switch -q -C b27 origin/release/1.20
bump_with_tool 1.20.1
commit "chore(release): bump version to 1.20.1 (#27)"
bump_commit=$(git rev-parse HEAD)
git push -q origin "HEAD:refs/pull/27/head"
git switch -q main
bump_fixture 27 1.20.1
run next release/1.20
expect_exit "next with the rebuilt bump request" 0
expect_out "next with the rebuilt bump request" "phase=pr"
expect_out "next with the rebuilt bump request" "pr=27"
rm "$DATA/bump-prs"

# The bump merged into the line; the release waits for its tag.
git push -q origin "$bump_commit:refs/heads/release/1.20"
# The tag waits for the previous release to be published, as preflight does.
echo true >"$DATA/release-v1.20.0"
run next release/1.20
expect_fail "next in the tag phase under a draft previous release" "v1.20.0 is not published yet"
echo false >"$DATA/release-v1.20.0"
run next release/1.20
expect_exit "next after the bump merged" 0
expect_out "next after the bump merged" "version=1.20.1"
expect_out "next after the bump merged" "phase=tag"
expect_out "next after the bump merged" "commit=$bump_commit"
expect_out "next after the bump merged" "pr=27"
expect_out "next after the bump merged" "bump"$'\t'"$bump_commit"$'\t'"chore(release): bump version to 1.20.1 (#27)"
expect_not_out "next after the bump merged" "after_bump="

# A backport merged after the bump waits for the next patch.
edit l.txt "fix(l): late backport" x
git push -q origin main
cherry_pick_onto 1.20 "$(git rev-parse HEAD)"
run next release/1.20
expect_exit "next with a late fix" 0
expect_out "next with a late fix" "phase=tag"
expect_out "next with a late fix" "after_bump=1"
expect_not_out "next with a late fix" "fix(l): late backport"

release_tag "$bump_commit" v1.20.1
run next release/1.20
expect_exit "next after the patch release" 0
expect_out "next after the patch release" "base=v1.20.1"
expect_out "next after the patch release" "version=1.20.2"
expect_out "next after the patch release" "phase=prepare"
expect_out "next after the patch release" "fix"$'\t'"$(git rev-parse origin/release/1.20)"$'\t'"fix(l): late backport"

echo true >"$DATA/release-v1.20.1"
run next release/1.20
expect_exit "next with a draft previous release" 0
expect_out "next with a draft previous release" "published=false"
rm "$DATA/release-v1.20.1"
run next release/1.20
expect_exit "next with an unpublished previous release" 0
expect_out "next with an unpublished previous release" "published=false"
echo false >"$DATA/release-v1.20.1"

git tag -a -m v1.20.3 v1.20.3 main
git push -q origin refs/tags/v1.20.3
run next release/1.20
expect_fail "next under a later tag of the line" "v1.20.3 already exists on origin, and the next patch of release/1.20 is v1.20.2"
git push -q origin --delete refs/tags/v1.20.3
git tag -d v1.20.3 >/dev/null

# A bump merged and then reverted leaves the line waiting for a new bump.
git switch -q -C l1.20 origin/release/1.20
bump_with_tool 1.20.2
commit "chore(release): bump version to 1.20.2 (#30)"
bump30=$(git rev-parse HEAD)
git push -q origin "HEAD:refs/heads/release/1.20"
git switch -q main
run next release/1.20
expect_exit "next with a second bump merged" 0
expect_out "next with a second bump merged" "version=1.20.2"
expect_out "next with a second bump merged" "phase=tag"
expect_out "next with a second bump merged" "pr=30"
revert_on_line 1.20
run next release/1.20
expect_exit "next with the bump reverted" 0
expect_out "next with the bump reverted" "version=1.20.2"
expect_out "next with the bump reverted" "phase=prepare"
expect_not_out "next with the bump reverted" "phase=tag"
expect_not_out "next with the bump reverted" "after_bump="

# A tag outside the version grammar of the release workflow is no release.
git tag -a -m v1.20.1234567890 v1.20.1234567890 origin/release/1.20
git push -q origin refs/tags/v1.20.1234567890
run next release/1.20
expect_out "next under a tag outside the version grammar" "version=1.20.2"
open_line 1.1234567890
run next release/1.1234567890
expect_exit "next of a line outside the version grammar" 2

# A line holds an internal change main holds, then a feature made on it alone.
edit ci1.txt "ci(a): tune the schedule" one
git push -q origin main
cherry_pick_onto 1.3 "$(git rev-parse HEAD)"
run next release/1.3
expect_exit "next of a line with an internal change main holds" 0
expect_out "next of a line with an internal change main holds" "internal"$'\t'"$(git rev-parse origin/release/1.3)"$'\t'"ci(a): tune the schedule"
expect_out "next of a line with an internal change main holds" $'\t'"main=held"
on_line 1.3 a.txt "feat(a): add a mode on the line" one two three four
run next release/1.3
expect_exit "next of a line with a feature made on it alone" 0
expect_out "next of a line with a feature made on it alone" "feat"$'\t'"$(git rev-parse origin/release/1.3)"$'\t'"feat(a): add a mode on the line"
expect_out "next of a line with a feature made on it alone" $'\t'"main=lacks"
# A bump in name only is no release.
on_line 1.3 a.txt "chore(release): bump version to 1.3.1 (#23)" one two three
run next release/1.3
expect_fail "next under a bump that sets no version" "the bump of release/1.3 changes a.txt, which a version bump never touches"

open_line 1.4
run next release/1.4
expect_fail "next of a line without a release" "origin/release/1.4 holds no tag; release 1.4.0 from main first"
run lines
expect_block release/1.4 "released="
expect_block release/1.4 "published=false"
expect_block release/1.4 "unreleased=0"
# A line deleted on origin is no line to work on.
git --git-dir="$test_root/origin.git" update-ref -d refs/heads/release/1.4
run next release/1.4
expect_fail "next of a line deleted on origin" "origin has no release line release/1.4"
git rev-parse -q --verify origin/release/1.4 >/dev/null && fail "next: the deleted line lingered locally"

open_line 9.9
release_tag "$(git rev-parse origin/release/9.9)" v9.9.999999999
run next release/9.9
expect_fail "next of a line whose next patch overflows the grammar" "outside the version grammar of the release workflow"

# A change main reverted and the line reverted after it is undone within the
# patch.
open_released_line 1.5
edit k.txt "fix(k): a fix undone again" x
git push -q origin main
cherry_pick_onto 1.5 "$(git rev-parse HEAD)"
undone_fix=$(git rev-parse origin/release/1.5)
revert_on_line 1.5
git revert --no-edit HEAD >/dev/null
git push -q origin main
run next release/1.5
expect_exit "next of a fix undone on main and on the line" 0
expect_out "next of a fix undone on main and on the line" "reverted"$'\t'"$undone_fix"$'\t''fix(k): a fix undone again'
expect_out "next of a fix undone on main and on the line" $'\t'"undone=yes main=lacks"
edit k.txt "feat(k): a feature undone again" y
git push -q origin main
cherry_pick_onto 1.5 "$(git rev-parse HEAD)"
revert_on_line 1.5
git revert --no-edit HEAD >/dev/null
git push -q origin main
run next release/1.5

# Changes of other classes that main holds are listed with their classes.
edit ci2.txt "ci(k): tune the schedule" z
git push -q origin main
cherry_pick_onto 1.5 "$(git rev-parse HEAD)"
run next release/1.5
expect_exit "next of a line with an internal change and an undone fix" 0
expect_out "next of a line with an internal change and an undone fix" "internal"$'\t'"$(git rev-parse origin/release/1.5)"$'\t'"ci(k): tune the schedule"
expect_out "next of a line with an internal change and an undone fix" $'\t'"main=held"
edit s.txt "feat(s): a mode main holds" x
git push -q origin main
cherry_pick_onto 1.5 "$(git rev-parse HEAD)"
run next release/1.5
expect_exit "next of a line with a backported feature" 0
expect_out "next of a line with a backported feature" "feat"$'\t'"$(git rev-parse origin/release/1.5)"$'\t''feat(s): a mode main holds'
expect_out "next of a line with a backported feature" $'\t'"main=held"

# A performance change main holds is listed as one.
open_released_line 1.16
edit p2.txt "perf(p2): a faster path" x
git push -q origin main
cherry_pick_onto 1.16 "$(git rev-parse HEAD)"
run next release/1.16
expect_exit "next of a line with a backported performance change" 0
expect_out "next of a line with a backported performance change" "perf"$'\t'"$(git rev-parse origin/release/1.16)"$'\t''perf(p2): a faster path'
expect_out "next of a line with a backported performance change" $'\t'"main=held"

# A change made on the line alone is reported as lacking on main, whatever
# its class.
open_released_line 1.7
on_line 1.7 p.txt "fix(p): only on the line" x
run next release/1.7
expect_exit "next of a line with changes made on it alone" 0
expect_out "next of a line with changes made on it alone" "fix"$'\t'"$(git rev-parse origin/release/1.7)"$'\t''fix(p): only on the line'
expect_out "next of a line with changes made on it alone" $'\t'"main=lacks"
open_released_line 1.14
edit n14.txt "fix(n14): a fix main holds" x
git push -q origin main
cherry_pick_onto 1.14 "$(git rev-parse HEAD)"
on_line 1.14 c14.txt "ci(c14): made on the line" x
run next release/1.14

# A bump that reaches the line only through the second parent of a merge is
# not pending: its tag would sit off the first-parent history.
git switch -q -C side13 origin/release/1.3
bump_with_tool 1.3.2
commit "chore(release): bump version to 1.3.2 (#40)"
side_bump=$(git rev-parse HEAD)
git switch -q -C l1.3 origin/release/1.3
git merge -q --no-ff -m "chore(release): take the side branch" side13
git push -q origin "HEAD:refs/heads/release/1.3"
git switch -q main
run next release/1.3
expect_fail "next with a bump behind a merge" "the bump of release/1.3 changes a.txt, which a version bump never touches"
expect_not_out "next with a bump behind a merge" "commit=$side_bump"

# A merge commit on a line is counted, since it hides what it brought in.
open_released_line 1.6
git switch -q -C side16 origin/release/1.6
edit m.txt "feat(m): hidden in a merge" x
git switch -q -C l1.6 origin/release/1.6
git merge -q --no-ff -m "chore(release): take another side branch" side16
git push -q origin "HEAD:refs/heads/release/1.6"
git switch -q main
run next release/1.6
expect_exit "next of a line with a merge commit" 0
expect_out "next of a line with a merge commit" "merges=1"
run lines
expect_block release/1.6 "merges=1"

# A fix that main reverted after its backport is no fix to release, and no
# source of another backport.
edit f.txt "fix(f): a short-lived fix (#28)" x
git push -q origin main
fix_on_main=$(git rev-parse HEAD)
cherry_pick_onto 1.20 "$fix_on_main"
undone_commit=$(git rev-parse origin/release/1.20)
git revert --no-edit HEAD >/dev/null
git push -q origin main
pr_fixture 28 main "$fix_on_main" MERGED "fix(f): a short-lived fix"
run check 28 release/1.20
expect_stop "check of a fix reverted on main" 3 "was reverted on main"
run pick 28 release/1.20
expect_stop "pick of a fix reverted on main" 3 "was reverted on main"
run next release/1.20

# A change labelled as a version bump is audited by what it changes.
on_line 1.20 a.txt "chore(release): bump version to nothing" one two three five
labelled_commit=$(git rev-parse origin/release/1.20)
run lines
expect_out "lines" "not_on_main_commit=$labelled_commit chore(release): bump version to nothing"
run next release/1.20

# A tag the line reaches only through the second parent of a merge is not its
# release, as the preflight reads first-parent history only.
release_tag "$topic_commit" v1.20.9
run lines
expect_block release/1.20 "released=v1.20.1"
run next release/1.20
expect_fail "next under a tag off the first-parent history" "v1.20.9 already exists on origin, and the next patch of release/1.20 is v1.20.2"

# The overview: open pull requests of a line, the audit, reverts and bumps.
printf 'release/1.20\nrelease/1.20\nrelease/1.9\n' >"$DATA/open-branches"
git push -q origin --delete refs/tags/v1.20.9
git tag -d v1.20.9 >/dev/null
run lines
expect_exit "lines at the end" 0
expect_block release/1.20 "released=v1.20.1"
expect_block release/1.20 "unreleased=5"
expect_block release/1.20 "open_prs=2"
expect_block release/1.20 "not_on_main=1"
expect_block release/1.20 "differs=0"
expect_block release/1.20 "reverted_on_main=1"
expect_block release/1.20 "merges=0"
expect_block release/1.20 "bumps=2"
expect_out "lines at the end" "not_on_main_commit=$labelled_commit chore(release): bump version to nothing"
expect_out "lines at the end" "reverted_on_main_commit=$undone_commit fix(f): a short-lived fix (#28)"
expect_out "lines at the end" "bump_commit=$(git rev-parse origin/release/1.20~3) chore(release): bump version to 1.20.2 (#30)"
expect_not_out "lines at the end" "not_on_main_commit=$bump_commit"
expect_not_out "lines at the end" "not_on_main_commit=$undone_commit"
expect_not_out "lines at the end" "not_on_main_commit=$side_bump"
expect_block release/1.3 "unreleased=4"
expect_block release/1.3 "not_on_main=3"
expect_block release/1.3 "merges=1"
expect_block release/1.3 "bumps=1"
expect_block release/1.5 "unreleased=6"
expect_block release/1.5 "not_on_main=0"
expect_block release/1.7 "not_on_main=1"
expect_block release/9.9 "released=v9.9.999999999"
expect_not_out "lines at the end" "line=release/alpha"
expect_not_out "lines at the end" "line=release/1.4"
expect_not_out "lines at the end" "line=release/1.1234567890"

# A revert that predates a change, or that was reverted again, leaves it standing.
edit q.txt "fix(q): a name used before" one
git push -q origin main
git revert --no-edit HEAD >/dev/null
git push -q origin main
edit q.txt "fix(q): a name used before" two
git push -q origin main
pr_fixture 33 main "$(git rev-parse HEAD)" MERGED "fix(q): a name used before"
run check 33 release/1.20
expect_exit "check of a fix that shares its subject with a reverted one" 0

edit r.txt "fix(r): back again" x
standing=$(git rev-parse HEAD)
git push -q origin main
git revert --no-edit HEAD >/dev/null
git revert --no-edit HEAD >/dev/null
# GitHub names the second revert after the first one; git calls it a reapply.
git commit -q --amend -m 'Revert "Revert "fix(r): back again""' -m "This reverts commit $(git rev-parse "HEAD^")."
git push -q origin main
pr_fixture 34 main "$standing" MERGED "fix(r): back again"
run check 34 release/1.20
expect_exit "check of a fix whose revert was reverted" 0

# A revert that names one of two commits of one subject undoes that one only.
edit d1.txt "fix(dup2): one subject" one
git push -q origin main
dup_one=$(git rev-parse HEAD)
edit d2.txt "fix(dup2): one subject" two
git push -q origin main
git revert --no-edit HEAD >/dev/null
git push -q origin main
pr_fixture 36 main "$dup_one" MERGED "fix(dup2): one subject"
run check 36 release/1.20
expect_exit "check of a fix whose subject shares a reverted commit" 0

# A revert that names another commit is not one of the change of its title,
# even when that title names the change alone.
edit z1.txt "fix(relit): relanded" one
git push -q origin main
relit_first=$(git rev-parse HEAD)
edit z2.txt "fix(relit): relanded" two
git push -q origin main
relit_again=$(git rev-parse HEAD)
git revert --no-edit "$relit_first" >/dev/null
git push -q origin main
pr_fixture 39 main "$relit_again" MERGED "fix(relit): relanded"
run check 39 release/1.20
expect_exit "check of a relanded fix whose earlier copy was reverted" 0

# A revert that names no commit undoes a commit of its subject only when that
# subject names one commit.
edit e1.txt "fix(dup3): one subject" one
git push -q origin main
dup3_one=$(git rev-parse HEAD)
edit e2.txt "fix(dup3): one subject" two
git push -q origin main
commit 'Revert "fix(dup3): one subject"'
git push -q origin main
pr_fixture 38 main "$dup3_one" MERGED "fix(dup3): one subject"
run check 38 release/1.20
expect_exit "check of a fix under an ambiguous revert subject" 0

# A chain of reverts and reapplies is followed to its end: an even number of
# operations leaves the change standing, an odd one undoes it.
edit chain.txt "fix(chain): a long chain" x
git push -q origin main
chain_fix=$(git rev-parse HEAD)
for step in 1 2 3 4; do
	git revert --no-edit HEAD >/dev/null
done
git push -q origin main
pr_fixture 37 main "$chain_fix" MERGED "fix(chain): a long chain"
run check 37 release/1.20
expect_exit "check of a fix restored four operations later" 0
git revert --no-edit HEAD >/dev/null
git push -q origin main
run check 37 release/1.20
expect_stop "check of a fix undone five operations later" 3 "was reverted on main"

# That is so for a revert of its origin and for an ordinary commit that
# rewrote the same lines, as the feature above did to the parser fix.
git revert --no-edit "$writer_on_main" >/dev/null
git push -q origin main
run lines
expect_block release/1.2 "reverted_on_main=2"
expect_block release/1.2 "differs=0"
expect_out "lines" "reverted_on_main_commit=$parser_on_line fix(a): repair the parser (#7)"
expect_out "lines" "reverted_on_main_commit=$deviating_commit fix(b): repair the writer (#9)"

# A backport merged without its cherry-pick origin is known by its patch.
open_released_line 1.10
edit v.txt "fix(v): carried without a trace" x
git push -q origin main
git switch -q -C l1.10 origin/release/1.10
GIT_COMMITTER_DATE="2024-01-01T00:00:00 +0000" git cherry-pick "$(git rev-parse main)" >/dev/null
git push -q origin "HEAD:refs/heads/release/1.10"
git switch -q main
run next release/1.10
expect_exit "next of a line with a backport that left no origin" 0
expect_out "next of a line with a backport that left no origin" "fix"$'\t'"$(git rev-parse origin/release/1.10)"$'\t'"fix(v): carried without a trace"

# A patch that differs from the one on main in whitespace only is another patch.
edit y.txt "feat(y): a file" a b c d e f g
git push -q origin main
open_line 1.11
edit y.txt "fix(y): the loud line" a b c D e f g
git push -q origin main
pr_fixture 35 main "$(git rev-parse HEAD)" MERGED "fix(y): the loud line"
on_line 1.11 y.txt "style(y): a leading space" ' a' b c d e f g
run check 35 release/1.11
expect_out "check of a fix over other whitespace" "line=release/1.11"$'\t'"state=differs"
open_released_line 1.12
edit w.txt "fix(w): plain" x
git push -q origin main
git switch -q -C l1.12 origin/release/1.12
printf ' x\n' >w.txt
git add w.txt
GIT_COMMITTER_DATE="2024-04-01T00:00:00 +0000" git commit -q -m "fix(w): plain"
git push -q origin "HEAD:refs/heads/release/1.12"
git switch -q main
run lines
expect_block release/1.12 "not_on_main=1"
run next release/1.12

# A backport without its origin whose patch main reverted is no fix to release.
open_released_line 1.15
edit g.txt "fix(g): undone up there" x
git push -q origin main
git switch -q -C l1.15 origin/release/1.15
GIT_COMMITTER_DATE="2024-05-01T00:00:00 +0000" git cherry-pick "$(git rev-parse main)" >/dev/null
git push -q origin "HEAD:refs/heads/release/1.15"
git switch -q main
git revert --no-edit HEAD >/dev/null
git push -q origin main
run next release/1.15
run lines
expect_block release/1.15 "not_on_main=1"
expect_block release/1.15 "reverted_on_main=0"

# A revert that names no commit undoes the one commit of its title.
open_released_line 1.17
edit lone.txt "feat(lone): alone" x
git push -q origin main
cherry_pick_onto 1.17 "$(git rev-parse HEAD)"
lone_on_line=$(git rev-parse origin/release/1.17)
git switch -q -C l1.17 origin/release/1.17
git revert --no-edit HEAD >/dev/null
git commit -q --amend -m 'Revert "feat(lone): alone"'
git push -q origin "HEAD:refs/heads/release/1.17"
git switch -q main
run next release/1.17
expect_out "next with a revert that names no commit" "reverted"$'\t'"$lone_on_line"$'\t'"feat(lone): alone"

# A backport whose origin main reverted stays a patch of main while main
# holds the same patch in a later commit.
open_released_line 1.19
edit back.txt "fix(back): back by demand" x
git push -q origin main
cherry_pick_onto 1.19 "$(git rev-parse HEAD)"
git revert --no-edit HEAD >/dev/null
git push -q origin main
edit back.txt "fix(back): reintroduced" x
git push -q origin main
run next release/1.19
expect_exit "next with a backport main reintroduced" 0
run lines
expect_block release/1.19 "reverted_on_main=0"
expect_block release/1.19 "not_on_main=0"

# Git names a revert of a revert a reapply; GitHub names it after the revert
# and keeps no commit in its body.
open_released_line 1.22
edit f22.txt "fix(f22): a fix to release" x
git push -q origin main
cherry_pick_onto 1.22 "$(git rev-parse HEAD)"
git switch -q -C l1.22 origin/release/1.22
bump_with_tool 1.22.1
commit "chore(release): bump version to 1.22.1 (#70)"
bump22=$(git rev-parse HEAD)
git revert --no-edit HEAD >/dev/null
git revert --no-edit HEAD >/dev/null
git push -q origin "HEAD:refs/heads/release/1.22"
git switch -q main
run next release/1.22
expect_exit "next with the bump reapplied, as git names it" 0
expect_out "next with the bump reapplied, as git names it" "phase=tag"
expect_out "next with the bump reapplied, as git names it" "commit=$bump22"
expect_out "next with the bump reapplied, as git names it" "after_bump=2"

open_released_line 1.23
edit f23.txt "fix(f23): a fix to release" x
git push -q origin main
cherry_pick_onto 1.23 "$(git rev-parse HEAD)"
git switch -q -C l1.23 origin/release/1.23
bump_with_tool 1.23.1
commit "chore(release): bump version to 1.23.1 (#71)"
bump23=$(git rev-parse HEAD)
git revert --no-edit HEAD >/dev/null
git revert --no-edit HEAD >/dev/null
# GitHub names a revert of a revert after the revert and keeps no commit in its body.
git commit -q --amend -m 'Revert "Revert "chore(release): bump version to 1.23.1 (#71)""'
git push -q origin "HEAD:refs/heads/release/1.23"
git switch -q main
run next release/1.23
expect_exit "next with the bump reapplied, as GitHub names it" 0
expect_out "next with the bump reapplied, as GitHub names it" "phase=tag"
expect_out "next with the bump reapplied, as GitHub names it" "commit=$bump23"
expect_out "next with the bump reapplied, as GitHub names it" "after_bump=2"
run lines
expect_block release/1.22 "bumps=3"
expect_block release/1.22 "not_on_main=0"
expect_block release/1.23 "bumps=3"
expect_block release/1.23 "not_on_main=0"

# There each must change exactly what the bump below changed.
release_tag "$bump22" v1.22.1
release_tag "$bump23" v1.23.1
edit g22.txt "fix(g22): a later fix" x
git push -q origin main
cherry_pick_onto 1.22 "$(git rev-parse HEAD)"
git switch -q -C l1.22 origin/release/1.22
bump_with_tool 1.22.2
commit "chore(release): bump version to 1.22.2 (#72)"
newer_bump22=$(git rev-parse HEAD)
git push -q origin "HEAD:refs/heads/release/1.22"
git switch -q main
run next release/1.22
expect_exit "next over a reapplication inside the patch" 0
expect_out "next over a reapplication inside the patch" "phase=tag"
expect_out "next over a reapplication inside the patch" "commit=$newer_bump22"
cherry_pick_onto 1.23 "$(git rev-parse HEAD)"
git switch -q -C l1.23 origin/release/1.23
bump_with_tool 1.23.2
commit "chore(release): bump version to 1.23.2 (#73)"
newer_bump23=$(git rev-parse HEAD)
git push -q origin "HEAD:refs/heads/release/1.23"
git switch -q main
run next release/1.23
expect_exit "next over a GitHub-named reapplication inside the patch" 0
expect_out "next over a GitHub-named reapplication inside the patch" "phase=tag"
expect_out "next over a GitHub-named reapplication inside the patch" "commit=$newer_bump23"

# Two identical blocks give two different changes one patch id: the same
# edit in the other block is no patch of main.
edit blocks.txt "feat(blocks): identical blocks" p q r a s t u p q r a s t u
git push -q origin main
open_released_line 1.21
edit blocks.txt "fix(blocks): the first block" p q r A s t u p q r a s t u
first_block=$(git rev-parse HEAD)
git push -q origin main
git switch -q -C l1.21 origin/release/1.21
printf '%s\n' p q r a s t u p q r A s t u >blocks.txt
git add blocks.txt
git commit -q -m "fix(blocks): the first block"
second_block=$(git rev-parse HEAD)
git push -q origin "HEAD:refs/heads/release/1.21"
git switch -q main
[[ $(git diff "$first_block^" "$first_block" | git patch-id --verbatim) == "$(git diff "$second_block^" "$second_block" | git patch-id --verbatim)" ]] ||
	fail "the scenario gives the two changes different patch ids"
run lines
expect_block release/1.21 "not_on_main=1"
run next release/1.21

# A claimed origin counts only when main holds that commit under the subject
# of the commit that claims it.
open_released_line 1.26
git switch -q -C l1.26 origin/release/1.26
printf 'y\n' > forged.txt
git add forged.txt
git commit -q -m "fix(forged): made on the line" -m "(cherry picked from commit $writer_on_main)"
git push -q origin "HEAD:refs/heads/release/1.26"
git switch -q main
run lines
expect_block release/1.26 "not_on_main=1"
expect_block release/1.26 "differs=0"
run next release/1.26

# A change main removed again, by a commit that is no revert, is not held.
open_released_line 1.27
edit h27.txt "fix(h27): a fix" x
git push -q origin main
cherry_pick_onto 1.27 "$(git rev-parse HEAD)"
git rm -q h27.txt
commit "chore(h27): drop the file"
git push -q origin main
run next release/1.27
run lines
expect_block release/1.27 "reverted_on_main=1"

# A later change on main to the same lines builds on a fix; it does not
# undo it, so the backport of the fix stays held.
open_released_line 1.29
edit s29.txt "fix(s29): a first version" one
git push -q origin main
cherry_pick_onto 1.29 "$(git rev-parse HEAD)"
edit s29.txt "fix(s29): a second version" two
git push -q origin main
run next release/1.29
expect_exit "next of a line with a backport main built upon" 0

# An origin that names a commit outside main, under the same subject, is no
# origin.
open_released_line 1.30
git switch -q -C l1.30 origin/release/1.30
printf 'one\n' > twin-a.txt
git add twin-a.txt
git commit -q -m "fix(z30): twins"
twin=$(git rev-parse HEAD)
printf 'two\n' > twin-b.txt
git add twin-b.txt
git commit -q -m "fix(z30): twins" -m "(cherry picked from commit $twin)"
git push -q origin "HEAD:refs/heads/release/1.30"
git switch -q main
run lines
expect_block release/1.30 "not_on_main=2"
expect_block release/1.30 "reverted_on_main=0"
expect_block release/1.30 "differs=0"
run next release/1.30

# An accidental newer bump, reverted before any tag, leaves the valid bump
# below it the release waiting for its tag.
open_released_line 1.32
edit f32.txt "fix(f32): a fix to release" x
git push -q origin main
cherry_pick_onto 1.32 "$(git rev-parse HEAD)"
git switch -q -C l1.32 origin/release/1.32
bump_with_tool 1.32.1
commit "chore(release): bump version to 1.32.1 (#90)"
valid_bump=$(git rev-parse HEAD)
bump_with_tool 1.32.2
commit "chore(release): bump version to 1.32.2 (#91)"
git revert --no-edit HEAD >/dev/null
git push -q origin "HEAD:refs/heads/release/1.32"
git switch -q main
run next release/1.32
expect_exit "next under an accidental newer bump, reverted" 0
expect_out "next under an accidental newer bump, reverted" "version=1.32.1"
expect_out "next under an accidental newer bump, reverted" "phase=tag"
expect_out "next under an accidental newer bump, reverted" "commit=$valid_bump"
expect_out "next under an accidental newer bump, reverted" "after_bump=2"

# A fix that removed one path and changed another is held while main keeps
# both as the fix left them, though later edits touched the other path.
edit gone36.txt "feat(gone36): a file to remove" keep
edit kept36.txt "feat(kept36): a file to change" old
git push -q origin main
open_released_line 1.36
git rm -q gone36.txt
printf 'fixed\n' > kept36.txt
git add kept36.txt
git commit -q -m "fix(n36): remove one and fix the other"
git push -q origin main
cherry_pick_onto 1.36 "$(git rev-parse HEAD)"
printf 'fixed again\n' > kept36.txt
git commit -qam "fix(n36): build on the fix"
git push -q origin main
run next release/1.36
expect_exit "next of a line with a backport main built upon beside a removed path" 0

# A maintainer line whose date is not a date date -R could write is no entry
# of a bump.
git switch -q -C b37 origin/release/1.20
bump_with_tool 1.20.2
sed -i -E '5s/  .*$/  Mon, 99 Jan 2026 99:99:99 +9999/' debian/changelog
git add debian/changelog
commit "chore(release): bump version to 1.20.2 (#37)"
bump_fixture 37 1.20.2
git push -q origin "HEAD:refs/pull/37/head"
git switch -q main
run next release/1.20
expect_fail "next with a bump request whose date is out of range" "no maintainer line with a valid date"
git switch -q -C b38 origin/release/1.20
bump_with_tool 1.20.2
sed -i -E '5s/  .*$/  Wed, 29 Nov 2026 12:00:00 +0000/' debian/changelog
git add debian/changelog
commit "chore(release): bump version to 1.20.2 (#38)"
bump_fixture 38 1.20.2
git push -q origin "HEAD:refs/pull/38/head"
git switch -q main
run next release/1.20
expect_fail "next with a bump request whose weekday does not match its date" "no maintainer line with a valid date"
# The 30th of February rolls into March, a Monday as it happens.
git switch -q -C b39 origin/release/1.20
bump_with_tool 1.20.2
sed -i -E '5s/  .*$/  Mon, 30 Feb 2026 12:00:00 +0000/' debian/changelog
git add debian/changelog
commit "chore(release): bump version to 1.20.2 (#39)"
bump_fixture 39 1.20.2
git push -q origin "HEAD:refs/pull/39/head"
git switch -q main
run next release/1.20
expect_fail "next with a bump request whose date is no calendar day" "no maintainer line with a valid date"
rm "$DATA/bump-prs"

# A line that moves on origin right after the fetch leaves the overview on
# the snapshot the fetch produced.
cat >"$test_root/late-advance" <<'SH'
#!/bin/bash
git upload-pack "$@"
status=$?
# A commit only origin knows, put on the line once the fetch is served.
tip=$(git --git-dir="$LATE_ORIGIN" rev-parse refs/heads/release/1.3)
late=$(git --git-dir="$LATE_ORIGIN" commit-tree "$tip^{tree}" -p "$tip" -m "late on origin")
git --git-dir="$LATE_ORIGIN" update-ref refs/heads/release/1.3 "$late"
exit $status
SH
chmod +x "$test_root/late-advance"
git config remote.origin.uploadpack "$test_root/late-advance"
export LATE_ORIGIN="$test_root/origin.git"
run lines
git config --unset remote.origin.uploadpack
expect_exit "lines while a line moves on origin after the fetch" 0
expect_block release/1.3 "unreleased=4"

# A fix of which main put one path back to what it was is not held, though
# another path of it moved on.
printf 'a\n' > p40.txt
printf 'b\n' > q40.txt
git add p40.txt q40.txt
git commit -q -m "feat(n40): two files"
git push -q origin main
open_released_line 1.40
printf 'A\n' > p40.txt
printf 'B\n' > q40.txt
git add p40.txt q40.txt
git commit -q -m "fix(n40): both files"
git push -q origin main
cherry_pick_onto 1.40 "$(git rev-parse HEAD)"
printf 'a\n' > p40.txt
printf 'Z\n' > q40.txt
git add p40.txt q40.txt
git commit -q -m "fix(n40): take one back and rewrite the other"
git push -q origin main
run next release/1.40
run lines
expect_block release/1.40 "reverted_on_main=1"

# A maintainer line whose year Debian does not accept is no entry of a bump.
git switch -q -C b41 origin/release/1.20
bump_with_tool 1.20.2
sed -i -E '5s/  .*$/  Sun, 01 Jan 1899 00:00:00 +0000/' debian/changelog
git add debian/changelog
commit "chore(release): bump version to 1.20.2 (#41)"
bump_fixture 41 1.20.2
git push -q origin "HEAD:refs/pull/41/head"
git switch -q main
run next release/1.20
expect_fail "next with a bump request whose date lies before 1900" "no maintainer line with a valid date"

# A NUL byte in the changelog is a difference, not nothing: dropped, it
# would leave the entry of the generated bump.
git switch -q -C b42 origin/release/1.20
cp debian/changelog "$test_root/changelog.before"
bump_with_tool 1.20.2
# The entry the bump helper wrote, with a NUL byte before the version of the
# bullet: dropped, it would read exactly like the generated one.
{
	printf 'yanet2 (1.20.2) unstable; urgency=medium\n\n  * Release\000 1.20.2.\n\n'
	sed -n 5p debian/changelog
	printf '\n'
	cat "$test_root/changelog.before"
} >debian/changelog.new
mv debian/changelog.new debian/changelog
git add debian/changelog
commit "chore(release): bump version to 1.20.2 (#42)"
bump_fixture 42 1.20.2
git push -q origin "HEAD:refs/pull/42/head"
git switch -q main
run next release/1.20
expect_fail "next with a bump request whose changelog holds a NUL byte" "holds a NUL byte"
rm "$DATA/bump-prs"

# A change of a file mode alone is held while main keeps the mode, whatever
# it did since to the content of the file.
printf '#!/bin/sh\nexit 0\n' > tool50.sh
git add tool50.sh
git commit -q -m "feat(tool50): a script"
git push -q origin main
open_released_line 1.50
chmod +x tool50.sh
git add tool50.sh
git commit -q -m "fix(tool50): make the script runnable"
git push -q origin main
cherry_pick_onto 1.50 "$(git rev-parse HEAD)"
printf '#!/bin/sh\nexit 1\n' > tool50.sh
git commit -qam "fix(tool50): exit with a status"
git push -q origin main
run next release/1.50
expect_exit "next of a line with a backport of a mode change" 0

# A mode main put back is that part of the change gone, whatever main did
# since to the content.
printf '#!/bin/sh\nexit 0\n' > tool55.sh
git add tool55.sh
git commit -q -m "feat(tool55): a script"
git push -q origin main
open_released_line 1.55
chmod +x tool55.sh
git add tool55.sh
git commit -q -m "fix(tool55): make the script runnable"
git push -q origin main
cherry_pick_onto 1.55 "$(git rev-parse HEAD)"
printf '#!/bin/sh\nexit 1\n' > tool55.sh
chmod -x tool55.sh
git add tool55.sh
git commit -q -m "fix(tool55): a plain file that exits with a status"
git push -q origin main
run next release/1.55

# A revert of a change the release already shipped is a change of its own:
# reported and released like a fix.
edit base54.txt "fix(base54): a fix of the release" x
git push -q origin main
open_released_line 1.54
git revert --no-edit HEAD >/dev/null
git push -q origin main
cherry_pick_onto 1.54 "$(git rev-parse HEAD)"
undo54=$(git rev-parse origin/release/1.54)
run next release/1.54
expect_exit "next of a line that reverts a fix of its release" 0
expect_out "next of a line that reverts a fix of its release" "revert"$'\t'"$undo54"$'\t''Revert "fix(base54): a fix of the release"'

# A gitlink a change advanced and main advanced again is held: it has no
# content to merge, it only points further.
gitlink_a=$(git rev-parse HEAD)
git update-index --add --cacheinfo "160000,$gitlink_a,deps/lib"
git commit -q -m "feat(deps): a gitlink"
git push -q origin main
open_released_line 1.60
gitlink_b=$(git rev-parse HEAD)
git update-index --cacheinfo "160000,$gitlink_b,deps/lib"
git commit -q -m "fix(deps): advance the gitlink"
git push -q origin main
cherry_pick_onto 1.60 "$(git rev-parse HEAD)"
gitlink_c=$(git rev-parse HEAD)
git update-index --cacheinfo "160000,$gitlink_c,deps/lib"
git commit -q -m "fix(deps): advance the gitlink again"
git push -q origin main
run next release/1.60
expect_exit "next of a line with a backport of a gitlink change" 0

# A revert that names a commit of the release undoes that one, not a commit
# of the patch that happens to carry the same subject.
edit same61.txt "feat(t61): a title" one
git push -q origin main
released61=$(git rev-parse HEAD)
open_released_line 1.61
edit other61.txt "feat(t61): a title" two
git push -q origin main
cherry_pick_onto 1.61 "$(git rev-parse HEAD)"
git revert --no-edit "$released61" >/dev/null
git push -q origin main
cherry_pick_onto 1.61 "$(git rev-parse HEAD)"
run next release/1.61
expect_out "next over a revert of a released change beside a same-titled commit" "revert"$'\t'"$(git rev-parse origin/release/1.61)"$'\t''Revert "feat(t61): a title"'

# A release entry the line already carries makes no bump of it: the bump
# must add the entry itself.
open_released_line 1.62
git switch -q -C preload62 main
printf 'yanet2 (1.62.1) unstable; urgency=medium\n\n  * Release 1.62.1.\n\n -- Test <test@example.com>  Mon, 01 Jan 2024 00:00:00 +0000\n\n' |
	cat - debian/changelog >debian/changelog.new
mv debian/changelog.new debian/changelog
git add debian/changelog
git commit -q -m "chore(deb): preload the changelog with the next version"
git push -q origin HEAD:main
git switch -q main
git pull -q --ff-only origin main
cherry_pick_onto 1.62 "$(git rev-parse HEAD)"
git switch -q -C l1.62 origin/release/1.62
bump_with_tool 1.62.1
commit "chore(release): bump version to 1.62.1 (#102)"
git push -q origin "HEAD:refs/heads/release/1.62"
git switch -q main
run next release/1.62
expect_fail "next under a bump that adds no release entry" "does not add the release entry"

# A NUL byte in the maintainer line, which no shell string would carry, is
# found as well.
git switch -q -C b63 origin/release/1.20
cp debian/changelog "$test_root/changelog.before"
bump_with_tool 1.20.2
{
	printf 'yanet2 (1.20.2) unstable; urgency=medium\n\n  * Release 1.20.2.\n\n -- Test <test@example.com>\000  Mon, 01 Jan 2024 00:00:00 +0000\n\n'
	cat "$test_root/changelog.before"
} >debian/changelog
git add debian/changelog
commit "chore(release): bump version to 1.20.2 (#63)"
bump_fixture 63 1.20.2
git push -q origin "HEAD:refs/pull/63/head"
git switch -q main
run next release/1.20
expect_fail "next with a NUL byte in the maintainer line" "holds a NUL byte"

# A leap second is no time of a release date.
git switch -q -C b64 origin/release/1.20
bump_with_tool 1.20.2
sed -i -E '5s/  .*$/  Mon, 30 Nov 2026 12:00:60 +0000/' debian/changelog
git add debian/changelog
commit "chore(release): bump version to 1.20.2 (#64)"
bump_fixture 64 1.20.2
git push -q origin "HEAD:refs/pull/64/head"
git switch -q main
run next release/1.20
expect_fail "next with a leap second in the release date" "no maintainer line with a valid date"
rm "$DATA/bump-prs"

# A line that inherited the commit and reverted it on its own.
edit b.txt "fix(b): repair the lexer (#66)" alpha beta
fix_lexer=$(git rev-parse HEAD)
git push -q origin main
pr_fixture 66 main "$fix_lexer" MERGED "fix(b): repair the lexer"
open_line 1.63
revert_on_line 1.63
run check 66 release/1.63
expect_exit "check on a line that reverted the commit it inherited" 0
expect_out "check on a line that reverted the commit it inherited" "line=release/1.63"$'\t'"state=identical"

# The same line, once the change is carried back.
cherry_pick_onto 1.63 "$fix_lexer"
run check 66 release/1.63
expect_exit "check on a line that carried back the commit it inherited" 5
expect_out "check on a line that carried back the commit it inherited" "line=release/1.63"$'\t'"state=present"

# A path of main that became a gitlink no longer shows a change to a file.
git rm -q b.txt
git update-index --add --cacheinfo "160000,$(git rev-parse HEAD),b.txt"
commit "chore(deps): take the lexer from a submodule (#67)"
git push -q origin main
run lines
expect_exit "lines under a fix whose file became a gitlink on main" 0
expect_block release/1.63 "reverted_on_main=1"

# A reapply of a change the release took away before it shipped counts as
# the change it names.
edit base64.txt "fix(base64): a fix of the release" x
git push -q origin main
open_line 1.64
revert_on_line 1.64
release_tag "$(git rev-parse origin/release/1.64)" v1.64.0
git fetch -q origin
revert_on_line 1.64
run next release/1.64
expect_exit "next of a line that reapplies a fix its release reverted" 0
expect_out "next of a line that reapplies a fix its release reverted" "fix"$'\t'"$(git rev-parse origin/release/1.64)"$'\t''Reapply "fix(base64): a fix of the release"'
edit base65.txt "feat(base65): a feature of the release" x
git push -q origin main
open_line 1.65
revert_on_line 1.65
release_tag "$(git rev-parse origin/release/1.65)" v1.65.0
git fetch -q origin
revert_on_line 1.65
# A reapply of a feature the release reverted is listed as that feature.
run next release/1.65
expect_exit "next of a line that reapplies a feature its release reverted" 0
expect_out "next of a line that reapplies a feature its release reverted" "feat"$'\t'"$(git rev-parse origin/release/1.65)"$'\t''Reapply "feat(base65): a feature of the release"'
expect_out "next of a line that reapplies a feature its release reverted" $'\t'"main=held"
# A commit made on a line and carried to main with its trailer names that
# line first when backported again; main is its origin.
open_line 1.67
release_tag "$(git rev-parse origin/release/1.67)" v1.67.0
git fetch -q origin
open_line 1.66
git switch -q -C l1.66 origin/release/1.66
edit f.txt "fix(f66): a fix made on a line" one
git push -q origin "HEAD:refs/heads/release/1.66"
git switch -q main
git cherry-pick -x l1.66 >/dev/null
printf 'one\ntwo\n' >f.txt
git commit -q --amend -a --no-edit
to_main66=$(git rev-parse HEAD)
git push -q origin main
git switch -q -C l1.67 origin/release/1.67
git cherry-pick -x "$to_main66" >/dev/null
printf 'one\nthree\n' >f.txt
git commit -q --amend -a --no-edit
git push -q origin "HEAD:refs/heads/release/1.67"
git switch -q main
[[ $(git log -1 --format=%b origin/release/1.67 | grep -c 'cherry picked from') == 2 ]] || fail "the backport names one origin only"
run next release/1.67
expect_exit "next of a line that backports a forward port with a resolution" 0
expect_out "next of a line that backports a forward port with a resolution" "fix"$'\t'"$(git rev-parse origin/release/1.67)"$'\t''fix(f66): a fix made on a line'
# A path deleted and put back exactly as the change left it is still not the
# path the change made.
edit i.txt "chore(i): a file" y
git push -q origin main
open_line 1.68
edit i.txt "fix(i68): a recreated file" x
git push -q origin main
cherry_pick_onto 1.68 "$(git rev-parse origin/main)"
git rm -q i.txt
commit "chore(i): drop the file"
edit i.txt "chore(i): take the file back" x
git push -q origin main
run lines
expect_exit "lines under a change whose file was recreated on main" 0
expect_block release/1.68 "reverted_on_main=1"

# A commit labelled as a version bump of another version, which bump-version
# does not produce, is reported as such.
open_released_line 1.77
on_line 1.77 a.txt "chore(release): bump version to 1.77.9 (#90)" x
labelled=$(git rev-parse origin/release/1.77)
run next release/1.77
expect_exit "next of a line with a bump in name only" 0
expect_out "next of a line with a bump in name only" "bump"$'\t'"$labelled"$'\t''chore(release): bump version to 1.77.9 (#90)'
expect_out "next of a line with a bump in name only" $'\t'"bump=not-generated"

# A revert of a merged bump with no body, merged under its title with the
# number of its request, undoes the bump the same.
open_released_line 1.78
git switch -q -C l1.78 origin/release/1.78
bump_with_tool 1.78.1
commit "chore(release): bump version to 1.78.1 (#91)"
git revert --no-edit HEAD >/dev/null
git commit -q --amend --no-edit -m 'Revert "chore(release): bump version to 1.78.1 (#91)" (#92)'
git push -q origin "HEAD:refs/heads/release/1.78"
git switch -q main
run next release/1.78
expect_exit "next with a bump reverted under its title and request number" 0
expect_out "next with a bump reverted under its title and request number" "phase=prepare"
expect_not_out "next with a bump reverted under its title and request number" "phase=tag"
expect_out "next with a bump reverted under its title and request number" "reverted"$'\t'"$(git rev-parse "origin/release/1.78^")"$'\t''chore(release): bump version to 1.78.1 (#91)'
expect_out "next with a bump reverted under its title and request number" $'\t'"undone=yes bump=verified v1.78.1"

# A merge after the bump waits for the next patch and is not counted in the
# patch.
open_released_line 1.79
git switch -q -C l1.79 origin/release/1.79
bump_with_tool 1.79.1
commit "chore(release): bump version to 1.79.1 (#93)"
git push -q origin "HEAD:refs/heads/release/1.79"
git switch -q -C side79 origin/release/1.79
edit side79.txt "fix(side79): after the bump" x
git switch -q -C l1.79 origin/release/1.79
git merge -q --no-ff -m "chore(release): take a side branch" side79
git push -q origin "HEAD:refs/heads/release/1.79"
git switch -q main
run next release/1.79
expect_exit "next with a merge after the bump" 0
expect_out "next with a merge after the bump" "phase=tag"
expect_out "next with a merge after the bump" "after_bump=1"
expect_out "next with a merge after the bump" "merges=0"

# A revert under another subject still cancels the commit of the patch its
# body names.
open_released_line 1.80
edit c80.txt "fix(c80): cancelled by a titled revert" x
git push -q origin main
cherry_pick_onto 1.80 "$(git rev-parse HEAD)"
git switch -q -C l1.80 origin/release/1.80
git revert --no-edit HEAD >/dev/null
git commit -q --amend --no-edit -m "fix(c80): take the fix back" -m "This reverts commit $(git rev-parse HEAD^)."
git push -q origin "HEAD:refs/heads/release/1.80"
git switch -q main
run next release/1.80
expect_exit "next of a line with a revert under another subject" 0
expect_out "next of a line with a revert under another subject" "internal"$'\t'"$(git rev-parse origin/release/1.80)"$'\t'"fix(c80): take the fix back"
expect_out "next of a line with a revert under another subject" $'\t'"cancels=yes main=lacks"
expect_out "next of a line with a revert under another subject" "reverted"$'\t'"$(git rev-parse "origin/release/1.80^")"$'\t'"fix(c80): cancelled by a titled revert"

# A deletion on a side branch, which the merge did not keep, is no deletion
# on main.
edit e81.txt "chore(e81): a file" y
git push -q origin main
open_line 1.81
edit e81.txt "fix(e81): kept through a merge" x
git push -q origin main
cherry_pick_onto 1.81 "$(git rev-parse HEAD)"
git switch -q -C side81 "$(git rev-parse origin/main^)"
git rm -q e81.txt
commit "chore(e81): drop the file"
git switch -q main
git merge -q side81 >/dev/null 2>&1 || {
	git add e81.txt
	git commit -q --no-edit
}
git push -q origin main
run lines
expect_exit "lines under a deletion a merge did not keep" 0
expect_block release/1.81 "reverted_on_main=0"

# A bump that also changes the mode of the changelog is not what the bump
# helper produces.
open_released_line 1.82
git switch -q -C l1.82 origin/release/1.82
bump_with_tool 1.82.1
chmod +x debian/changelog
git add debian/changelog
commit "chore(release): bump version to 1.82.1 (#95)"
git push -q origin "HEAD:refs/heads/release/1.82"
git switch -q main
run next release/1.82
expect_fail "next under a bump that changes the changelog mode" "is not the version bump that bump-version produces"

# A bump reverted and reapplied, both merged under their titles with the
# numbers of their requests, is the bump waiting for its tag again.
open_released_line 1.83
git switch -q -C l1.83 origin/release/1.83
bump_with_tool 1.83.1
commit "chore(release): bump version to 1.83.1 (#96)"
bump83=$(git rev-parse HEAD)
git revert --no-edit HEAD >/dev/null
git commit -q --amend --no-edit -m 'Revert "chore(release): bump version to 1.83.1 (#96)" (#97)'
git revert --no-edit HEAD >/dev/null
git commit -q --amend --no-edit -m 'Reapply "chore(release): bump version to 1.83.1 (#96)" (#98)'
git push -q origin "HEAD:refs/heads/release/1.83"
git switch -q main
run next release/1.83
expect_exit "next with a bump reverted and reapplied under request numbers" 0
expect_out "next with a bump reverted and reapplied under request numbers" "phase=tag"
expect_out "next with a bump reverted and reapplied under request numbers" "commit=$bump83"

# A commit a line took from main after its release, which main reverted since,
# is a change of the line that main lacks.
open_released_line 1.84
edit g84.txt "fix(g84): inherited and reverted on main" x
git push -q origin main
git push -q origin "main:refs/heads/release/1.84"
git fetch -q origin
git revert --no-edit HEAD >/dev/null
git push -q origin main
run lines
expect_exit "lines under a fix main reverted after the line took it" 0
expect_block release/1.84 "not_on_main=1"
expect_out "lines under a fix main reverted after the line took it" "not_on_main_commit=$(git rev-parse origin/release/1.84) fix(g84): inherited and reverted on main"

echo "backport helper tests passed"
