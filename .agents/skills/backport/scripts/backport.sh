#!/bin/bash
# Backports fixes merged into main onto the release lines and reports the patch
# release a line is ready for. See ../SKILL.md for the flow.
set -euo pipefail

# The version grammar of the release workflow: a component is up to nine digits.
part='(0|[1-9][0-9]{0,8})'
semver="$part\.$part\.$part"
line_re="^release/$part\.$part$"
bump_subject='chore(release): bump version to'
merged_re="^chore\(release\): bump version to ($semver) \(#([0-9]+)\)$"
request_jq_re='^chore\\(release\\): bump version to [0-9]+\\.[0-9]+\\.[0-9]+$'
# Codex keeps task worktrees in .agent-state/worktrees and sets WORKTREES for them.
worktrees=${WORKTREES:-.claude/worktrees}
# What a version bump rewrites: the files bump.sh apply of bump-version sets;
# the bump itself is verified against what that script produces.
version_files='meson\.build|([^/]+/)*Cargo\.(toml|lock)|web/package\.json|package-lock\.json|debian/changelog'
bump_script=$(cd -- "$(dirname -- "$0")" && pwd -P)/../../bump-version/scripts/bump.sh
bump_status=0 bump_output=''

usage() {
	cat >&2 <<'EOF'
usage: backport.sh lines
       backport.sh check <pull request> [line...]
       backport.sh pick [--any-class] <pull request> <line>
       backport.sh next [--any-class] <line>
EOF
	exit 2
}

fail() {
	echo "backport.sh: $*" >&2
	exit 1
}

# Stops with exit status 3: the pull request is no source of a backport.
stop() {
	echo "backport.sh: $*" >&2
	exit 3
}

# Refreshes main, the release lines and the release tags of origin.
#
# A line deleted on origin disappears here too, so nothing works on a stale one.
fetch() {
	git fetch -q --prune origin main '+refs/heads/release/*:refs/remotes/origin/release/*'
	# The lines and their tips are read from the refs the fetch just wrote.
	#
	# One snapshot: a line that moves on origin right after is not read before
	# its commits are here.
	line_refs=$(git for-each-ref --format='%(objectname) %(refname:lstrip=3)' 'refs/remotes/origin/release/')
	tags=$(git ls-remote --tags origin 'refs/tags/v*' | awk -v part="$part" '
		BEGIN { want = "^v" part "\\." part "\\." part "$" }
		{
			ref = $2
			sub("^refs/tags/", "", ref)
			peeled = sub(/\^\{\}$/, "", ref)
			if (ref !~ want) next
			if (peeled || !(ref in sha)) sha[ref] = $1
		}
		END { for (ref in sha) print substr(ref, 2), sha[ref] }' | sort -k1,1V)
}

# Whether the first of two versions is strictly greater than the second.
version_gt() {
	[[ $1 != "$2" && $(printf '%s\n%s\n' "$1" "$2" | sort -V | tail -1) == "$1" ]]
}

bump() {
	local major minor patch
	IFS=. read -r major minor patch <<<"$1"
	echo "$major.$minor.$((patch + 1))"
}

# Classes are those of bump-version, so a line and main read a subject alike.
classify() {
	local subject=$1 body=$2
	local breaking_re='^[a-z]+(\([^)]*\))?!:' change_re='^(feat|fix|perf)[(:]'
	if [[ $subject == "$bump_subject "* ]]; then
		echo bump
	elif [[ $subject =~ $breaking_re ]] || grep -qE '^BREAKING[ -]CHANGE:' <<<"$body"; then
		echo breaking
	elif [[ $subject =~ $change_re ]]; then
		echo "${BASH_REMATCH[1]}"
	else
		echo internal
	fi
}

# Whether the first commit is on the first-parent history of the second.
#
# grep consumes the whole list, so a history longer than a pipe buffer never
# ends the listing with a broken pipe under pipefail.
on_first_parent() {
	git rev-list --first-parent "$2" | grep -Fx "$1" >/dev/null
}

# Prints every release line on origin as "<tip> <name>", release/alpha left out.
origin_lines() {
	awk -v part="$part" '$2 ~ "^release/" part "\\." part "$"' <<<"$line_refs"
}

# Fails when origin no longer has the given release line.
require_line() {
	origin_lines | awk '{ print $2 }' | grep -Fx "$1" >/dev/null ||
		fail "origin has no release line $1"
}

# Prints "<version> <commit>" for every tag of a line, lowest version first.
line_tags() {
	printf '%s\n' "$tags" | awk -v line="$1" 'index($1, line ".") == 1'
}

# Resolves the highest tag a line holds on its first-parent history, as the
# preflight reads it.
#
# A line without a tag resolves to its fork point from main.
load_base() {
	local version sha
	base='' base_sha=''
	while read -r version sha; do
		[[ -n $version ]] || continue
		if on_first_parent "$sha" "origin/$1"; then
			base=$version base_sha=$sha
		fi
	done < <(line_tags "${1#release/}")
	[[ -n $base ]] || base_sha=$(git merge-base origin/main "origin/$1")
}

# Prints how a commit lands on a line.
#
# present  the line holds the commit and still shows its change
# already  the line holds the change, so the cherry-pick would be empty
# identical  it applies cleanly and gives the patch of main unchanged
# differs  it applies cleanly, but the context of the line changes the patch
# conflicts, then a tab and the paths it does not apply to
apply_state() {
	local sha=$1 line=$2 out tree status=0 path
	if git merge-base --is-ancestor "$sha" "origin/$line"; then
		# The commit can sit on the line and its change be gone: reverted
		# there alone, or edited away since.
		while read -r path; do
			[[ $(path_state "origin/$line" "$sha" "$path") == present ]] || break
			path=''
		done < <(git diff --name-only --no-renames "$sha^" "$sha")
		[[ -n $path ]] || {
			echo present
			return
		}
	fi
	out=$(git merge-tree --write-tree --no-messages --merge-base="$sha^" "origin/$line" "$sha") || status=$?
	if ((status == 1)); then
		printf 'conflicts\t%s\n' "$(awk -F '\t' 'NR > 1 && NF { print $2 }' <<<"$out" | sort -u | paste -sd, -)"
		return
	fi
	((status == 0)) || fail "cannot probe $sha on $line"
	tree=${out%%$'\n'*}
	if [[ $tree == "$(git rev-parse "origin/$line^{tree}")" ]]; then
		echo already
		return
	fi
	if same_change "origin/$line" "$tree" "$sha^" "$sha"; then echo identical; else echo differs; fi
}

# Resolves a pull request to its squash merge on main, one commit that
# carries the whole change, and to the subject and class of that commit.
load_pr() {
	local json state base count originals chain
	json=$(gh pr view "$1" --json state,baseRefName,mergeCommit,commits)
	state=$(jq -r .state <<<"$json")
	base=$(jq -r .baseRefName <<<"$json")
	[[ $state == MERGED && $base == main ]] ||
		stop "pull request #$1 is $state into $base, a backport starts from a fix merged into main"
	pr_sha=$(jq -r .mergeCommit.oid <<<"$json")
	on_first_parent "$pr_sha" origin/main ||
		stop "pull request #$1 was not squash-merged into main; cherry-pick its commits by hand"
	[[ $(git log -1 --format=%P "$pr_sha" | wc -w) -eq 1 ]] ||
		stop "pull request #$1 was merged with a merge commit; cherry-pick its commits by hand"
	if ! main_holds "$pr_sha"; then
		stop "pull request #$1 was reverted on main or never stayed there; a backport starts from a change main holds now"
	fi
	pr_subject=$(git log -1 --format=%s "$pr_sha")
	pr_class=$(classify "$pr_subject" "$(git log -1 --format=%b "$pr_sha")")
	# A series rebased onto main keeps its commits right below the last one,
	# each with the author and time of its original; a squash is one new commit.
	count=$(jq '.commits | length' <<<"$json")
	((count > 1)) || return 0
	git fetch -q origin "pull/$1/head"
	originals=$(git log --reverse --format='%an <%ae> %aI' FETCH_HEAD ^origin/main)
	[[ $(grep -c . <<<"$originals") -eq $count ]] ||
		stop "cannot tell how pull request #$1 was merged; cherry-pick its commits by hand"
	chain=$(git log --first-parent "-$((count - 1))" --format='%an <%ae> %aI' "$pr_sha^" | tac)
	[[ ${originals%$'\n'*} != "$chain" ]] ||
		stop "pull request #$1 was merged as a series; cherry-pick its commits by hand"
}

# Stops with exit status 4 unless the pull request is a fix.
#
# A class the user chose passes; a breaking change is
# never carried.
require_class() {
	if [[ $pr_class == breaking ]]; then
		echo "backport.sh: pull request #$pr is a breaking change, which no patch release carries" >&2
		exit 4
	fi
	[[ $1 == 1 || $pr_class == fix ]] || {
		echo "backport.sh: pull request #$pr is a $pr_class change and a backport carries a fix; continue with --any-class only when the user asks for it" >&2
		exit 4
	}
}

# Whether a commit changes version files only.
touches_version_files_only() {
	local file
	while read -r file; do
		[[ $file =~ ^($version_files)$ ]] || return 1
	done < <(git diff --name-only "$1^" "$1")
}

# Prints the commit that a cherry-pick on a line names as its origin, when
# main holds that commit under the subject of the one that names it.
cherry_origin() {
	local origin
	# The newest trailer is the immediate origin: a commit carried to main
	# with its trailer and backported again names the older commit first.
	while read -r origin; do
		if on_first_parent "$origin" origin/main &&
			[[ $(git log -1 --format=%s "$origin") == "$(git log -1 --format=%s "$1")" ]]; then
			echo "$origin"
			return 0
		fi
	done < <(git log -1 --format=%b "$1" | sed -n 's/^(cherry picked from commit \([0-9a-f]*\))$/\1/p' | tac)
}

# Prints the mode and the blob a path has in a tree, or nothing when the tree
# does not hold it.
entry_at() {
	local mode type blob
	read -r mode type blob _ < <(git ls-tree "$1" -- "$2") || true
	[[ -n $blob ]] && echo "$mode $blob"
}

# Whether two changes are the same: every path either touches has the same
# mode and content before and after.
#
# Where the change sits and its whitespace count, which an equal patch does
# not tell.
same_change() {
	local path
	while read -r path; do
		[[ -n $path ]] || continue
		[[ $(entry_at "$1" "$path") == $(entry_at "$3" "$path") && $(entry_at "$2" "$path") == $(entry_at "$4" "$path") ]] || return 1
	done < <({
		git diff --name-only --no-renames "$1" "$2"
		git diff --name-only --no-renames "$3" "$4"
	} | sort -u)
}

# Whether a title names a version bump, itself or under the labels a revert or
# a reapply puts on it.
bump_labelled() {
	local title=$1
	while [[ $title == 'Revert "'* || $title == 'Reapply "'* ]]; do
		title=${title#*\"}
	done
	[[ $title == "$bump_subject "* ]]
}

# Prints how the change a commit made to a path survives in a tree.
#
# gone  the path is back to what the commit found, was deleted and put back
#   on the way, or taking the change away from it changes nothing, whatever
#   else changed around it
# present  the change is still in the path, its content and its mode, or the
#   path moved on from it in a way that does not tell a change built on it
#   from one replacing it
# Each path is judged alone, so no other path that changed can be read as
# a rename of it.
path_state() {
	local tree=$1 commit=$2 path=$3 before after now dir state=present status=0
	before=$(entry_at "$commit^" "$path")
	after=$(entry_at "$commit" "$path")
	now=$(entry_at "$tree" "$path")
	if [[ -z $now ]]; then
		[[ -z $after ]] && echo present || echo gone
		return 0
	fi
	if [[ -z $after || $now == "$before" ]]; then
		echo gone
		return 0
	fi
	# A path of another type in its place is no path the change touched.
	if [[ ${after%% *} != "${now%% *}" && ( ${after%% *} == 160000 || ${after%% *} == 120000 || ${now%% *} == 160000 || ${now%% *} == 120000 ) ]]; then
		echo gone
		return 0
	fi
	# The mode the change gave the path is part of the change.
	if [[ -n $before && ${after%% *} != "${before%% *}" && ${now%% *} != "${after%% *}" ]]; then
		echo gone
		return 0
	fi
	# A path deleted and put back on the way is not the path the change
	# made, whatever it holds now.
	if [[ -n $(git log --diff-filter=D --format=%H "$commit..$tree" -- "$path") ]]; then
		echo gone
		return 0
	fi
	if [[ $now != "$after" ]]; then
		# A gitlink points at a commit and has no content to merge: moved on,
		# it counts as showing the change.
		if [[ -n $before && ${after%% *} != 160000 && ${after#* } != "${before#* }" ]]; then
			dir=$(mktemp -d)
			git cat-file blob "${after#* }" >"$dir/after"
			git cat-file blob "${before#* }" >"$dir/before"
			git cat-file blob "${now#* }" >"$dir/now"
			git merge-file -p "$dir/now" "$dir/after" "$dir/before" >"$dir/result" 2>/dev/null || status=$?
			((status == 0)) && cmp -s "$dir/result" "$dir/now" && state=gone
			rm -rf "$dir"
		fi
	fi
	echo "$state"
}

# Whether main holds the change of a commit now.
#
# A commit anywhere in the history of main carries the same change, path for
# path with the same content before and after, and every path it touches
# still shows it at the tip of main. Nothing undid it, whatever the commit
# that undid it is called. A path that moved on in a way that does not tell
# a change built on the fix from one replacing it counts as showing it: a
# release line may keep a fix main has rewritten since.
main_holds() {
	local sha=$1 want candidate path
	want=$(git diff "$sha^" "$sha" | git patch-id --verbatim)
	[[ -n $want ]] || return 1
	local -a files=()
	mapfile -t files < <(git diff --name-only --no-renames "$sha^" "$sha")
	while read -r candidate; do
		[[ -n $candidate ]] || continue
		[[ $(git diff "$candidate^" "$candidate" | git patch-id --verbatim) == "$want" ]] || continue
		same_change "$sha^" "$sha" "$candidate^" "$candidate" || continue
		for path in "${files[@]}"; do
			[[ $(path_state origin/main "$candidate" "$path") == present ]] || continue 2
		done
		return 0
	done < <(git log --format=%H origin/main -- "${files[@]}")
	return 1
}

# Whether a date is one date -R writes.
#
# A calendar day of its month with the weekday that day has, a time without a
# leap second and a zone offset in range.
valid_release_date() {
	local weekday day month year month_number canonical
	local re='^(Mon|Tue|Wed|Thu|Fri|Sat|Sun), (0[1-9]|[12][0-9]|3[01]) (Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) (19[0-9]{2}|[2-9][0-9]{3}) ([01][0-9]|2[0-3]):([0-5][0-9]):([0-5][0-9]) ([+-](0[0-9]|1[0-4])[0-5][0-9])$'
	[[ $1 =~ $re ]] || return 1
	weekday=${BASH_REMATCH[1]} day=${BASH_REMATCH[2]} month=${BASH_REMATCH[3]} year=${BASH_REMATCH[4]}
	case $month in
	Jan) month_number=01 ;;
	Feb) month_number=02 ;;
	Mar) month_number=03 ;;
	Apr) month_number=04 ;;
	May) month_number=05 ;;
	Jun) month_number=06 ;;
	Jul) month_number=07 ;;
	Aug) month_number=08 ;;
	Sep) month_number=09 ;;
	Oct) month_number=10 ;;
	Nov) month_number=11 ;;
	Dec) month_number=12 ;;
	esac
	canonical=$(LC_ALL=C date -u -d "$year-$month_number-$day 12:00:00" +"%a %F" 2>/dev/null) || return 1
	[[ $canonical == "$weekday $year-$month_number-$day" ]]
}

# Whether a tree is what a version bump makes of a commit, as bump-version
# writes it.
#
# The outcome is left in the status and the output of this helper for its
# caller: 0 for the bump itself, 1 for another tree, 2 when the bump helper
# failed, 3 for a changelog changed beyond the entry and 4 for a release
# entry without a maintainer line; the output says what differs.
matches_generated_bump() {
	local tree=$1 onto=$2 version=$3 worktree signature maintainer_re nulls
	# The maintainer line of a release entry: a name, a mail address, two
	# spaces, then the date.
	maintainer_re='^ -- .+ <[^<> @]+@[^<> @]+>  .+$'
	bump_status=0
	# The maintainer line is read through a shell string, which drops a NUL
	# byte.
	#
	# It is not part of the comparison of the files either, so the whole
	# changelog is searched for one first, counted without a string in between.
	nulls=$(git show "$tree:debian/changelog" | tr -d -c '\000' | wc -c)
	if ((nulls > 0)); then
		bump_status=4 bump_output="debian/changelog holds a NUL byte"
		return 1
	fi
	signature=$(git show "$tree:debian/changelog" | sed -n 5p)
	if [[ ! $signature =~ $maintainer_re ]] || ! valid_release_date "${signature##*>  }"; then
		bump_status=4 bump_output="debian/changelog has no maintainer line with a valid date in its new entry"
		return 1
	fi
	[[ -f $bump_script ]] || fail "the bump-version skill is missing at $bump_script"
	worktree=$(mktemp -d)
	git worktree add --detach -q "$worktree" "$onto"
	bump_output=$(cd "$worktree" && bash "$bump_script" apply "$version" 2>&1) || bump_status=2
	if ((bump_status == 0)); then
		bump_output=$(git -C "$worktree" diff --stat "$tree" -- . ':(exclude)debian/changelog')
		[[ -z $bump_output ]] || bump_status=1
	fi
	# The new entry names who released and when, which a request states in its
	# own words; everything else in the changelog is fixed.

	# The rest of the two files is compared as files, byte for byte.
	if ((bump_status == 0)) && ! cmp -s <(sed '5d' "$worktree/debian/changelog") <(git show "$tree:debian/changelog" | sed '5d'); then
		bump_status=3
	fi
	git worktree remove --force "$worktree"
	((bump_status == 0))
}

# Fails unless a commit is a version bump against its parent: one commit that
# adds the release entry and applies as bump-version would.
#
# The change is named in the diagnostics.
require_bump() {
	local what=$1 base=$2 head=$3 version=$4 onto=$5 file tree
	[[ -n $base && $(git rev-list --count "$base..$head") -eq 1 ]] ||
		fail "$what is not one commit on the history of the line"
	while read -r file; do
		[[ $file =~ ^($version_files)$ ]] || fail "$what changes $file, which a version bump never touches"
	done < <(git diff --name-only "$base" "$head")
	local entry="yanet2 ($version) unstable; urgency=medium"
	if [[ $(git show "$head:debian/changelog" | sed -n 1p) != "$entry" || $(git show "$base:debian/changelog" | sed -n 1p) == "$entry" ]]; then
		fail "$what does not add the release entry of $version to debian/changelog"
	fi
	if [[ $onto == "$base" ]]; then
		tree=$head
	else
		tree=$(git merge-tree --write-tree --no-messages --merge-base="$head^" "$onto" "$head") ||
			fail "$what does not apply onto the tip of the line"
	fi
	matches_generated_bump "$tree" "$onto" "$version" && return 0
	case $bump_status in
	2) fail "$what cannot be verified, bump-version failed: $bump_output" ;;
	3) fail "$what changes debian/changelog beyond the release entry" ;;
	4) fail "$what has a malformed release entry: $bump_output" ;;
	*) fail "$what is not the version bump that bump-version produces: $bump_output" ;;
	esac
}

# Whether a commit of the patch above a given one undoes it and is not
# undone itself by one above that.
#
# A revert names the commit it undoes in its body: the commit itself, or the
# commit of main a cherry-pick of it names, as when the revert of main is
# carried onto the line as well. A revert that names none, as after a squash
# merge, is known by its subject, when that names one commit of the patch
# only.
patch_reverts() {
	local index=$1 newer body other named=0 origin
	for ((other = patch_from; other < ${#sha[@]}; other++)); do
		[[ ${subject[other]} == "${subject[index]}" ]] && named=$((named + 1))
	done
	origin=$(cherry_origin "${sha[index]}")
	for ((newer = patch_from; newer < index; newer++)); do
		body=$(git log -1 --format=%b "${sha[newer]}")
		if [[ $body == *"This reverts commit ${sha[index]}"* || ( -n $origin && $body == *"This reverts commit $origin"* ) ]]; then
			:
		elif [[ $body != *"This reverts commit "* && ${subject[newer]} == "Revert \"${subject[index]}\"" && $named == 1 ]]; then
			:
		else
			continue
		fi
		patch_reverts "$newer" && continue
		return 0
	done
	return 1
}

# Whether a tree of the patch no longer holds the change of a commit of the
# patch list: whatever removed it and however that was resolved.
patch_lacks() {
	local tree=$1 index=$2 path
	while read -r path; do
		[[ $(path_state "$tree" "${sha[index]}" "$path") == gone ]] || return 1
	done < <(git diff --name-only --no-renames "${sha[index]}^" "${sha[index]}")
	return 0
}

# Whether the revert or the reapplication of a version bump in the patch list
# changes exactly what a bump changes.
#
# A revert undoes a bump of the list below it, and either mirrors the release
# the patch follows when that release is a bump tagged below its revert.
labelled_bump_change_below() {
	local index=$1 other
	for ((other = index + 1; other < ${#sha[@]}; other++)); do
		[[ ${kind[other]} == bump ]] || continue
		same_change "${sha[index]}" "${sha[index]}^" "${sha[other]}^" "${sha[other]}" && return 0
	done
	if [[ $(git log -1 --format=%s "$base_sha") == "$bump_subject "* ]]; then
		if same_change "${sha[index]}^" "${sha[index]}" "$base_sha^" "$base_sha"; then
			return 0
		fi
		if same_change "${sha[index]}" "${sha[index]}^" "$base_sha^" "$base_sha"; then
			# Taking the tagged bump away leaves the line below its release,
			# unless a later commit of the patch puts it back.
			patch_reverts "$index" && return 0
			return 2
		fi
	fi
	return 1
}

# Whether the revert at the given place of the patch list undoes a change of
# the list itself: the pair then cancels out and is no change of its own.
undoes_a_patch_commit() {
	local index=$1 other body inner
	body=$(git log -1 --format=%b "${sha[index]}")
	inner=${subject[index]#Revert \"}
	inner=${inner%\"}
	local other named=0 origin
	for ((other = patch_from; other < ${#sha[@]}; other++)); do
		origin=$(cherry_origin "${sha[other]}")
		if [[ $body == *"This reverts commit ${sha[other]}"* || ( -n $origin && $body == *"This reverts commit $origin"* ) ]]; then
			return 0
		fi
		[[ ${subject[other]} == "$inner" ]] && named=$((named + 1))
	done
	# A revert that names a commit undoes that one; its subject counts only
	# when it names none, and names one commit of the patch.
	[[ $body != *"This reverts commit "* && $named == 1 ]]
}

cmd_lines() {
	local open_prs slug draft dir tip line base base_sha unreleased published
	local sha title origin audit=() not_on_main differs reverted bumps merges
	fetch
	slug=$(gh repo view --json nameWithOwner --jq .nameWithOwner)
	# Each release and each count of requests is asked for on its own, since a
	# listing of everything would stop at some limit.
	#
	# Every line asks at the same time, a few at a time.
	dir=$(mktemp -d)
	trap 'rm -rf "$dir"' RETURN
	while read -r tip line; do
		(
			load_base "$line"
			published=false
			draft=$(gh release view "v$base" --json isDraft --jq .isDraft 2>/dev/null || echo true)
			[[ -z $base || $draft != false ]] || published=true
			open_prs=$(gh api -X GET search/issues -f q="repo:$slug is:pr is:open base:$line" -f per_page=1 --jq .total_count) || exit 1
			printf '%s %s\n' "$published" "$open_prs" >"$dir/${line//\//-}.facts"
		) &
		while (( $(jobs -rp | wc -l) >= 8 )); do wait -n || true; done
	done < <(origin_lines)
	wait
	while read -r tip line; do
		load_base "$line"
		[[ -f "$dir/${line//\//-}.facts" ]] || fail "no answer for $line"
		read -r published open_prs <"$dir/${line//\//-}.facts"
		unreleased=$(git rev-list --count --first-parent "$base_sha..$tip")
		merges=$(git rev-list --count --merges "$base_sha..$tip")
		# Every commit of the line that main does not hold is one of four kinds.
		#
		# A backport whose origin main reverted, a version bump known by its
		# content, a backport that had to deviate, or a change main lacks.
		audit=()
		not_on_main=0
		differs=0
		reverted=0
		bumps=0
		while read -r sha title; do
			origin=$(cherry_origin "$sha")
			# A backport that had to deviate is one whose origin main holds.
			if ! main_holds "$sha"; then
				if [[ -z $origin ]]; then
					if bump_labelled "$title" && touches_version_files_only "$sha"; then
						bumps=$((bumps + 1))
						audit+=("bump_commit=$sha $title")
					else
						not_on_main=$((not_on_main + 1))
						audit+=("not_on_main_commit=$sha $title")
					fi
				elif main_holds "$origin"; then
					differs=$((differs + 1))
					audit+=("differs_commit=$sha $title")
				else
					reverted=$((reverted + 1))
					audit+=("reverted_on_main_commit=$sha $title")
				fi
			fi
		done < <(git rev-list --format='%H %s' origin/main.."$tip" --no-commit-header)
		{
			printf 'line=%s\ntip=%s\nreleased=%s\npublished=%s\nunreleased=%s\nopen_prs=%s\nnot_on_main=%s\ndiffers=%s\nreverted_on_main=%s\nmerges=%s\nbumps=%s\n' \
				"$line" "$tip" "${base:+v$base}" "$published" "$unreleased" \
				"$open_prs" "$not_on_main" "$differs" "$reverted" "$merges" "$bumps"
			((${#audit[@]})) && printf '%s\n' "${audit[@]}"
			echo
		}
	done < <(origin_lines)
}

cmd_check() {
	local pr=${1:-}
	(($#)) && shift
	[[ $pr =~ ^[0-9]+$ ]] || usage
	local line explicit=$#
	for line in "$@"; do
		[[ $line =~ $line_re ]] || usage
	done
	fetch
	for line in "$@"; do
		require_line "$line"
	done
	local -a all=()
	mapfile -t all < <(origin_lines | awk '{ print $2 }')
	if ((explicit == 0)); then
		((${#all[@]})) || fail "origin has no release line"
		set -- "${all[@]}"
	fi

	load_pr "$pr"
	local changed
	read -r changed < <(git diff --numstat "$pr_sha^" "$pr_sha" |
		awk '{ add += $1; del += $2; files++ } END { print files " files, +" (add + 0) " -" (del + 0) }')
	printf 'pr=%s\nsha=%s\nsubject=%s\nclass=%s\nsize=%s\n' "$pr" "$pr_sha" "$pr_subject" "$pr_class" "$changed"

	local state applied=0
	for line in "$@"; do
		state=$(apply_state "$pr_sha" "$line")
		printf 'line=%s\tstate=%s\n' "$line" "$state"
		case $state in
		present | already) ;;
		*) applied=1 ;;
		esac
	done
	require_class 0
	((applied)) || {
		echo "backport.sh: the change of pull request #$pr is already on every line" >&2
		exit 5
	}
}

cmd_pick() {
	local any=0
	[[ ${1:-} != --any-class ]] || {
		any=1
		shift
	}
	local pr=${1:-} line=${2:-}
	[[ $pr =~ ^[0-9]+$ && $line =~ $line_re && $# -eq 2 ]] || usage
	fetch
	require_line "$line"
	load_pr "$pr"
	require_class "$any"
	local state
	state=$(apply_state "$pr_sha" "$line")
	case $state in
	present | already)
		echo "backport.sh: the change of pull request #$pr is already on $line" >&2
		exit 5
		;;
	esac

	local root worktree branch status=0 output
	root=$(git rev-parse --show-toplevel)
	worktree="$root/$worktrees/backport-$pr-${line#release/}"
	branch="backport/$pr-to-${line//\//-}"
	git worktree add -q "$worktree" -b "$branch" "origin/$line"
	output=$(git -C "$worktree" cherry-pick -x "$pr_sha" 2>&1 >/dev/null) || status=$?
	if ((status)) && [[ -z $(git -C "$worktree" diff --name-only --diff-filter=U) ]]; then
		git worktree remove --force "$worktree"
		git branch -q -D "$branch"
		fail "the cherry-pick of pull request #$pr into $line failed: $output"
	fi
	printf 'pr=%s\nsha=%s\nsubject=%s\nline=%s\nstate=%s\nworktree=%s\nbranch=%s\n' \
		"$pr" "$pr_sha" "$pr_subject" "$line" "${state%%$'\t'*}" "$worktree" "$branch"
	if ((status)); then
		echo "backport.sh: the cherry-pick of pull request #$pr into $line conflicts; resolve it in the worktree and run git cherry-pick --continue there" >&2
		exit 6
	fi
	if (cd "$worktree" && same_change HEAD^ HEAD "$pr_sha^" "$pr_sha"); then echo patch=identical; else echo patch=differs; fi
}

cmd_next() {
	local any=0
	[[ ${1:-} != --any-class ]] || {
		any=1
		shift
	}
	local line=${1:-}
	[[ $line =~ $line_re && $# -eq 1 ]] || usage
	fetch
	require_line "$line"
	local base base_sha version entry outside='' slug
	slug=$(gh repo view --json nameWithOwner --jq .nameWithOwner)
	load_base "$line"
	[[ -n $base ]] || fail "origin/$line holds no tag; release ${line#release/}.0 from main first"
	version=$(bump "$base" patch)
	[[ $version =~ ^$semver$ ]] || fail "the next patch of $line is outside the version grammar of the release workflow"
	while read -r entry; do
		[[ -n $entry ]] || continue
		version_gt "$version" "${entry%% *}" || outside=${outside:-v${entry%% *}}
	done < <(line_tags "${line#release/}")
	[[ -z $outside ]] || fail "$outside already exists on origin, and the next patch of $line is v$version"

	local target_sha draft
	target_sha=$(git rev-parse "origin/$line")
	draft=$(gh release view "v$base" --json isDraft --jq .isDraft 2>/dev/null || echo true)
	printf 'line=%s\nbase=v%s\nbase_sha=%s\ntarget_sha=%s\nversion=%s\npublished=%s\n' \
		"$line" "$base" "$base_sha" "$target_sha" "$version" "$([[ $draft == false ]] && echo true || echo false)"

	# Newest first, as git log lists the line since its last release.
	local -a sha=() subject=() kind=()
	local record head body class index
	while IFS=$'\x1f' read -r -d $'\x1e' record head body; do
		record=${record#$'\n'}
		sha+=("$record")
		subject+=("$head")
		class=$(classify "$head" "$body")
		kind+=("$class")
	done < <(git log --first-parent --format='%H%x1f%s%x1f%b%x1e' "$base_sha..$target_sha")
	((${#sha[@]})) || {
		echo "backport.sh: nothing on $line since v$base" >&2
		exit 3
	}

	# The newest bump that names the next patch and that no standing revert
	# undoes is the release waiting for its tag.
	#
	# Whatever merged after it waits for the next patch. A bump reverted for
	# good, one of another version or one in name only is a change the policy
	# below judges.
	local first=${#sha[@]} phase=prepare pr pr_version policy=0 user_facing=0 title patch_from=0
	for index in "${!kind[@]}"; do
		[[ ${kind[index]} == bump ]] || continue
		[[ ${subject[index]} =~ $merged_re && ${BASH_REMATCH[1]} == "$version" ]] || continue
		patch_reverts "$index" && continue
		first=$index phase=tag pr_version=${BASH_REMATCH[1]} pr=${BASH_REMATCH[5]}
		break
	done
	if [[ $phase == tag ]]; then
		[[ $pr_version == "$version" ]] || fail "$line bumps to $pr_version, but its next patch is v$version"
		[[ $draft == false ]] || fail "v$base is not published yet; preflight publishes v$version only after it"
		require_bump "the bump of $line" "${sha[first]}^" "${sha[first]}" "$version" "${sha[first]}^"
		printf 'phase=tag\ncommit=%s\npr=%s\n' "${sha[first]}" "$pr"
	else
		first=0
		# The bump request is known by its whole title.
		#
		# Every open request of the line is listed to its last page, from a
		# listing without a ceiling or incomplete results, so that no number of
		# requests hides it.
		pr=$(gh api "repos/$slug/pulls?state=open&base=$line&per_page=100" --paginate \
			--jq ".[] | select(.title | test(\"$request_jq_re\")) | \"\(.number) \(.title)\"")
		if [[ $(grep -c . <<<"$pr") -gt 1 ]]; then
			fail "several bump requests are open for $line: ${pr//$'\n'/, }"
		fi
		if [[ -n $pr ]]; then
			pr_version=${pr##* }
			phase=pr
			[[ $pr_version == "$version" ]] ||
				fail "pull request ${pr%% *} bumps to $pr_version, but the next patch of $line is v$version"
			git fetch -q origin "pull/${pr%% *}/head"
			require_bump "pull request ${pr%% *}" "$(git merge-base "origin/$line" FETCH_HEAD)" "$(git rev-parse FETCH_HEAD)" "$version" "$target_sha"
			printf 'phase=pr\npr=%s\n' "${pr%% *}"
		else
			echo phase=prepare
		fi
	fi
	[[ $first -eq 0 || $phase != tag ]] || echo "after_bump=$first"
	patch_from=$first

	local newer body origin class merges tip labelled inner
	if [[ $phase == tag ]]; then tip=${sha[first]}; else tip=$target_sha; fi
	merges=$(git rev-list --count --merges "$base_sha..$tip")
	for ((index = first; index < ${#sha[@]}; index++)); do
		title=${subject[index]}
		class=${kind[index]}
		# A revert above a change in the same patch undoes it, unless a revert
		# above that restores it or a resolution left the change in place.
		#
		# An undone change is neither released nor judged, and a revert above
		# the bump is not in the patch.
		if patch_reverts "$index" && patch_lacks "$tip" "$index"; then class=reverted; fi
		# A revert of a change the release already shipped takes behavior
		# away: a change of its own, not bookkeeping.
		if [[ $class == internal && $title == 'Revert "'* ]] && ! undoes_a_patch_commit "$index"; then
			class=revert
		fi
		# A reapply of a change the release shipped and took away since gives
		# it back, so it counts as the change it names.
		if [[ $class == internal && $title == 'Reapply "'* ]] && ! undoes_a_patch_commit "$index"; then
			inner=${title#Reapply \"}
			class=$(classify "${inner%\"}" "$(git log -1 --format=%b "${sha[index]}")")
		fi
		printf '%s\t%s\t%s\n' "$class" "${sha[index]}" "$title"
		[[ $class != reverted ]] || continue
		# A change labelled as a version bump, or as the revert of one, is
		# judged by its content: the pending bump passed with the tag phase.
		if bump_labelled "$title"; then
			if [[ $title != "$bump_subject "* ]]; then
				labelled=0
				labelled_bump_change_below "$index" || labelled=$?
				case $labelled in
				0) continue ;;
				2)
					policy=1
					echo "backport.sh: $line holds $title, which takes away the release the patch follows and is not applied again" >&2
					continue
					;;
				esac
				policy=1
				echo "backport.sh: $line holds $title, labelled as the revert of a version bump but not that change" >&2
				continue
			fi
			if [[ $phase == tag && $index == first ]]; then continue; fi
			if [[ $title =~ $merged_re ]] && [[ ${BASH_REMATCH[1]} != "$version" ]] &&
				matches_generated_bump "${sha[index]}^{tree}" "${sha[index]}^" "${BASH_REMATCH[1]}"; then
				policy=1
				echo "backport.sh: $line holds $title, a version bump of another version than the next patch v$version" >&2
				continue
			fi
			if [[ $title =~ $merged_re ]] &&
				matches_generated_bump "${sha[index]}^{tree}" "${sha[index]}^" "${BASH_REMATCH[1]}"; then continue; fi
			policy=1
			echo "backport.sh: $line holds $title, labelled as a version bump but not the bump it names" >&2
			continue
		fi
		# Main first: every change the line releases is a change main holds now.
		#
		# Or it is a backport whose origin main holds, named under the subject
		# of that origin, when a resolution made the two differ.
		if ! main_holds "${sha[index]}"; then
			origin=$(cherry_origin "${sha[index]}")
			if [[ -z $origin ]] || ! main_holds "$origin"; then
				policy=1
				echo "backport.sh: $line holds $title, which main lacks: merge it there first" >&2
				continue
			fi
		fi
		if ((any)); then user_facing=1; fi
		case $class in
		breaking)
			user_facing=1
			policy=1
			echo "backport.sh: $line holds a breaking change, which no patch release carries: $title" >&2
			;;
		feat | perf)
			user_facing=1
			if ((any == 0)); then
				policy=1
				echo "backport.sh: $line holds a $class change and a backport carries a fix: $title" >&2
			fi
			;;
		fix) user_facing=1 ;;
		revert)
			user_facing=1
			inner=${title#Revert \"}
			# Undoing a feature takes it from the users of the release.
			if [[ $inner == feat* ]] && ((any == 0)); then
				policy=1
				echo "backport.sh: $line holds $title, the revert of a feature and a backport carries a fix" >&2
			fi
			;;
		esac
	done
	if ((merges)); then
		policy=1
		echo "backport.sh: $line holds $merges merge commit(s) in the patch, which hide what they brought in; only squash and rebase merges belong on a line" >&2
	fi
	((policy == 0)) || exit 5
	((user_facing)) || {
		echo "backport.sh: nothing user-facing on $line since v$base; release v$version only when the user asks for it" >&2
		exit 4
	}
}

(($#)) || usage
command=$1
shift
case $command in
lines) [[ $# -eq 0 ]] || usage; cmd_lines ;;
check) cmd_check "$@" ;;
pick) cmd_pick "$@" ;;
next) cmd_next "$@" ;;
*) usage ;;
esac
