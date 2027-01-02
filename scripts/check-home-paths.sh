#!/usr/bin/env bash
# Checks that every home directory in the repository's files is an invented
# one. The repository is public, and a captured screen, a log, or a report
# easily brings along the home directory of whoever made it.
#
# Reads what git would commit, then the files as they are, the new ones it does
# not ignore included, and prints the place of each other home directory, not
# the path: the log is public too. Exits 1 when there is one. Works with the
# Bash 3.2 of macOS.
set -euo pipefail

# The users that tests and docs invent. Add a name here only when it is nobody's.
invented='x|u|me|alice|dev1'

# A home directory as a path, its slashes escaped or not, and as Claude Code and
# Pi name a project's directory after it, with a dash for each slash.
path='/(Users|home)\\?/'
dashed='-Users-|/--?home-'
home="($path)[A-Za-z0-9_]([A-Za-z0-9._-]*[A-Za-z0-9_])?|($dashed)[A-Za-z0-9_]([A-Za-z0-9._]*[A-Za-z0-9_])?"

found=
for files in --cached --untracked; do
	found+=$(git grep "$files" --no-color -a -n -o -E -e "$home" -- :/)$'\n' || {
		status=$?
		[ "$status" -eq 1 ] || { echo "check-home-paths: git grep failed" >&2; exit 2; }
	}
done
real=$(sed -E -e '/^$/d' -e "\\#($path|$dashed)($invented)\$#d" <<<"$found" | cut -d: -f1,2 | sort -u)
[ -n "$real" ] || exit 0
{
	echo "check-home-paths: a home directory that is not an invented one, in:"
	printf '%s\n' "$real"
	echo "Write it with an invented user, such as /Users/me."
} >&2
exit 1
