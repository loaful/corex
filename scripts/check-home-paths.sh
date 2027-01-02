#!/usr/bin/env bash
# Checks that every home directory in the repository's files is an invented
# one. The repository is public, and a captured screen, a log, or a report
# easily brings along the home directory of whoever made it.
#
# Reads the files git tracks and the new ones it does not ignore, and prints
# the place of each other home directory, not the path: the log is public too.
# Exits 1 when there is one. Works with the Bash 3.2 of macOS.
set -euo pipefail

# The users that tests and docs invent. Add a name here only when it is nobody's.
invented='x|u|me|alice|dev1'

# A home directory as a path, and as Claude Code and Pi name a project's
# directory after it, with a dash for each slash.
home='/(Users|home)/[A-Za-z0-9_]([A-Za-z0-9._-]*[A-Za-z0-9_])?|-Users-[A-Za-z0-9_]([A-Za-z0-9._]*[A-Za-z0-9_])?'

found=$(git grep --untracked --no-color -a -n -o -E -e "$home" -- :/) || {
	status=$?
	[ "$status" -eq 1 ] || { echo "check-home-paths: git grep failed" >&2; exit 2; }
}
real=$(sed -E "\\#(/(Users|home)/|-Users-)($invented)\$#d" <<<"$found" | cut -d: -f1,2 | sort -u)
[ -n "$real" ] || exit 0
{
	echo "check-home-paths: a home directory that is not an invented one, in:"
	printf '%s\n' "$real"
	echo "Write it with an invented user, such as /Users/me."
} >&2
exit 1
