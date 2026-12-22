#!/bin/bash
# Checks who may read a Hub's Epics (docs/design.md, "The Operator") against a
# freshly built corex, as the user's own background job runs it: a LaunchAgent
# with ME_LANE=delegated and no agent above it. Exits 0 only when every read
# answers with what is there, every write is refused, and no file of the state
# directory changed but the bookkeeping a first `hub inbox` of a Hub keeps.
#
# A run from an agent's pane has that agent above it, so the checks run in a
# process orphaned first (its parent is init), with an environment built from
# nothing. It first proves corex takes that process for the user, and fails
# when corex does not. Everything lives in a temporary directory: the installed
# corex, its state, the per-user registries, Rex, and LaunchAgents are neither
# read nor written.
set -euo pipefail

session=session:01a1eac4-f222-7d79-9291-9a8a86d39ec3
block=block:01a1eac4-f222-7d79-9291-9a8a86d39ec4
server=unix:///job.sock

# ---- The orphaned half: check-background-reads.sh --orphaned <dir>

fail() {
	echo "FAIL: $*"
	failed=1
}

# corex_as LANE [NAME=VALUE...] -- ARGS: runs corex with only these variables
# set; its exit status is in $code, its envelope in $out.
corex_as() {
	local lane=$1 vars=()
	shift
	while [ "$1" != -- ]; do
		vars+=("$1")
		shift
	done
	shift
	code=0
	out=$(env -i HOME="$dir/home" PATH=/usr/bin:/bin XDG_CONFIG_HOME="$dir/home/.config" COREX_HOME="$state" COREX_REX="$dir/rex" \
		COREX_AMQ="$dir/amq" ME_HUB="$dir/hub" ME_LANE="$lane" ${vars[@]+"${vars[@]}"} "$dir/corex" "$@" </dev/null 2>&1) || code=$?
}

# reads WANT ARGS: the job runs ARGS and finds WANT in the answer.
reads() {
	local want=$1
	shift
	corex_as delegated -- "$@"
	if [ "$code" = 0 ] && [[ $out == *"$want"* ]]; then
		echo "ok: the job reads: $*"
	else
		fail "the job reads: $*: exit $code, want 0 and $want: $out"
	fi
}

# refused WHO REASON ARGS: the last corex_as was refused by the guard.
refused() {
	local who=$1 reason=$2
	shift 2
	if [ "$code" = 6 ] && [[ $out == *'"code":"guard_denied"'* && $out == *"\"reason\":\"$reason\""* ]]; then
		echo "ok: $who is refused: $*"
	else
		fail "$who is refused: $*: exit $code, want 6 guard_denied $reason: $out"
	fi
}

# writes ARGS: the job is refused ARGS, for real and as a dry run.
writes() {
	corex_as delegated -- "$@"
	refused "the job" delegated "$@"
	corex_as delegated -- "$@" --dry-run
	refused "the job" delegated "$@" --dry-run
}

files() {
	find "$dir/state" "$dir/hub" "$dir/home" -type f -exec shasum -a 256 {} + | sort -k 2
}

orphaned() {
	dir=$1 state=$1/state failed=0

	# corex takes this process for the user, once what started it is no longer
	# above it, so no refusal below is for that; the user's proposal is what
	# the job then reads.
	for _ in $(seq 50); do
		corex_as "" -- hub add "$dir/hub" --dry-run
		[ "$code" = 0 ] && break
		sleep 0.1
	done
	[ "$code" = 0 ] || { fail "this process is not taken for the user (is an agent above it?): exit $code: $out"; return 1; }
	corex_as "" -- epic amend "$session" --asked "also cover logout" --op-id check-1
	[ "$code" = 0 ] || { fail "the user's proposal: exit $code: $out"; return 1; }
	corex_as "" -- hub inbox
	[ "$code" = 0 ] || { fail "the user's inbox: exit $code: $out"; return 1; }
	files >"$dir/before"

	# What `me work sync` reads.
	reads '"job-epic"' epic list --hub="$dir/hub" --include-closed
	reads '"job-epic"' epic show "$session"
	reads '"contract_sha256_ok":true' epic grant "$session"
	reads '"am-1"' epic amend list --hub="$dir/hub"
	reads 'also cover logout' epic amend show am-1 --hub="$dir/hub"
	reads '"amend_state":"proposed"' hub inbox --hub="$dir/hub" --since=0 --limit=200
	reads '"claude-02"' agent list --session="$session" --fields=handle,kind,role,task,session_id,cwd,lifecycle,activity
	# The Operator's other reads.
	reads '"items":[]' epic artifacts "$session"
	reads '"items":[]' consult list --hub="$dir/hub"

	writes epic open other --cwd "$dir/hub" --asked "open it"
	writes epic close "$session" --asked "close it"
	writes epic revive "$session" --asked "revive it"
	writes epic materialize "$session" --into "$dir/materialized"
	writes epic amend "$session" --asked "more" --op-id check-2
	writes epic amend approve am-1 --expected-sha256 "$(printf '0%.0s' {1..64})" --asked "yes"
	writes epic amend drop am-1
	writes hub send "$session" --body "hi"
	writes hub reply 1 --body "hi"
	writes consult open q --asked "ask"
	writes consult close --op-id q
	writes hub add "$dir/hub"

	# The job's marker buys an agent nothing: a harness session, and a process
	# under a live agent (this one, recorded in a copy of the state).
	corex_as delegated CLAUDE_CODE_SESSION_ID=headless -- epic list
	refused "a harness session" delegated epic list
	cp -R "$dir/state" "$dir/state-agent"
	agent "$dir/state-agent" claude-03 $$
	state=$dir/state-agent
	corex_as delegated -- epic list
	refused "a process under an agent" operator_only epic list
	corex_as delegated -- hub inbox
	refused "a process under an agent" operator_only hub inbox

	[ ! -e "$dir/materialized" ] || fail "epic materialize wrote $dir/materialized"
	files >"$dir/after"
	if diff "$dir/before" "$dir/after"; then
		echo "ok: no file changed"
	else
		fail "the job changed the files above"
	fi

	# A Hub whose inbox no one has read: the job's read settles its store id,
	# as any reader's does, and writes no entry.
	state=$dir/state
	reads '"items":[]' hub inbox --hub="$dir/unread"
	files >"$dir/cold"
	new=$({ diff "$dir/after" "$dir/cold" || true; } | sed -n 's/^[<>].*\/hub-inbox\/[^/]*\///p' | sort | tr '\n' ' ')
	if [ "$new" = "hub.json inbox.jsonl inbox.lock " ] && grep -q "^$(printf '' | shasum -a 256 | cut -d ' ' -f 1) .*/inbox.jsonl\$" "$dir/cold"; then
		echo "ok: a first inbox read writes only its store id"
	else
		fail "a first inbox read wrote: $new"
	fi
	return "$failed"
}

# agent STATE HANDLE PID records a live implementer of the Epic.
agent() {
	mkdir -p "$1/identities" "$1/leases"
	cat >"$1/identities/$2.json" <<-EOF
		{"handle":"$2","kind":"claude","role":"implementer","delegated":true,"fence":{"server":"$server","session_id":"$session"}}
	EOF
	cat >"$1/leases/$2.json" <<-EOF
		{"handle":"$2","server":"$server","session_id":"$session","window_id":"window:1","block_id":"$block","incarnation":{"pid":$3},"acquired_at":"2026-01-01T00:00:00Z","epoch":1}
	EOF
}

if [ "${1:-}" = --orphaned ]; then
	echo $$ >"$2/pid"
	rc=0
	orphaned "$2" || rc=$?
	echo "$rc" >"$2/rc.tmp"
	mv "$2/rc.tmp" "$2/rc"
	exit
fi

# ---- The half that builds, seeds, and waits

root=$(cd "$(dirname "$0")/.." && pwd -P)
self=$root/scripts/$(basename "$0")
dir=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/corex-background-reads.XXXXXX")" && pwd -P)
trap 'rm -rf "$dir"' EXIT
mkdir -p "$dir/home" "$dir/hub" "$dir/unread" "$dir/fence"

# FenceRoot is where corex keeps its per-user registries (/tmp when released).
(cd "$root" && go build -ldflags "-X github.com/loaful/corex/internal/app.FenceRoot=$dir/fence" -o "$dir/corex" ./cmd/corex)

cat >"$dir/rex" <<EOF
#!/bin/sh
case "\$*" in
*whoami*) echo '{"instance_id":"i-1","endpoint":"$server"}' ;;
*"block ls"*) echo '{"blocks":[{"block_id":"$block","window_id":"window:1"}]}' ;;
*) exit 1 ;;
esac
EOF
printf '#!/bin/sh\nexit 1\n' >"$dir/amq"
chmod +x "$dir/rex" "$dir/amq"

# One open Epic of the Hub with its grant and its lead, as corex keeps them.
ext=$dir/state/amq-root/extensions/corex
epic=$ext/sessions/${session/:/_}
at=2026-01-01T00:00:00Z
mkdir -p "$ext/links" "$epic"
printf 'GOAL: check who may read\n' >"$dir/goal.md"
cat >"$ext/links/job.json" <<EOF
{"hub":"$server|$dir/hub","personal":{"server":"","session_id":""},"epic":{"server":"$server","session_id":"$session"},"created_at":"$at"}
EOF
cat >"$epic/lifecycle.json" <<EOF
{"session_id":"$session","server":"$server","hub":"$server|$dir/hub","name":"job-epic","state":"opened","opened_at":"$at","updated_at":"$at"}
EOF
cat >"$epic/grant.json" <<EOF
{"asked":"run it","relayed_by":"user","relayed_role":"user","relayed_at":"$at","session_id":"$session","contract":"$dir/goal.md","contract_sha256":"$(shasum -a 256 "$dir/goal.md" | cut -d ' ' -f 1)"}
EOF
agent "$dir/state" claude-02 999999

# The subshell ends at once, which leaves its child to init.
(env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin /bin/bash "$self" --orphaned "$dir" </dev/null >"$dir/log" 2>&1 &)
for _ in $(seq 600); do
	[ -e "$dir/rc" ] && break
	sleep 0.1
done
cat "$dir/log"
if [ ! -e "$dir/rc" ]; then
	kill "$(cat "$dir/pid")" 2>/dev/null || true
	echo "FAIL: the checks did not end within a minute"
	exit 1
fi
rc=$(cat "$dir/rc")
if [ "$rc" = 0 ]; then
	echo "PASS: the background job reads the Hub's Epics and changes nothing"
else
	echo "FAIL: see above"
fi
exit "$rc"
