#!/bin/bash
# Checks who may call corex (docs/design.md, "The Operator") against a freshly
# built corex, run by real processes. A run from an agent's pane has that agent
# above it, so only an orphaned process (its parent is init) shows who is
# admitted: the checks run in one, with an environment built from nothing.
#
#   1. Rule 0: a launch recorded by `corex __internal fence-exec` (the
#      bootstrap epic open, summon, and revive run) and every process under
#      it is refused every command of the Operator's with exit 6
#      guard_denied, reason execution_fence, whatever its environment says:
#      env -i, a rewritten COREX_HOME holding a personal agent's record of the
#      same pid, all of them. The user's own settings (cli.TierUser) are
#      refused it too, reason user_only. `corex acp` serves it nothing, with
#      or without --dangerously-skip-permissions.
#   2. Who passes the gate: the user, a personal agent, a standalone agent, a
#      harness no hook adopted; refused: an Epic's lead and reviewer, and a
#      record an earlier version marked delegated.
#   3. An Epic's agents read their own Epic.
#   4. No refused command changes a file.
#
# Everything lives in a temporary directory: the installed corex, its state,
# the per-user fence registry, Rex, and LaunchAgents are neither read nor
# written.
set -euo pipefail

session=session:01a1eac4-f222-7d79-9291-9a8a86d39ec3
plain=session:01a1eac4-f222-7d79-9291-9a8a86d39ec5
home=session:01a1eac4-f222-7d79-9291-9a8a86d39ec6
server=unix:///caller.sock

# ---- The orphaned half: check-caller-fence.sh --orphaned <dir>

ok() { echo "ok: $*"; }
fail() {
	echo "FAIL: $*"
	failed=1
}

# corex_as WHO [NAME=VALUE...] -- ARGS: runs corex as WHO with only these
# variables set, and leaves its exit status in $code and its envelope in $out.
# WHO is what runs above it: "user" for nothing; the name of a harness no hook
# adopted, a stand-in binary of that name; or the handle of a recorded agent,
# whose lease names the shell that then runs corex, in that agent's pane.
# What $asks prints, when it is set, is the command's stdin; it can read what
# the command answered so far in $dir/out.
corex_as() {
	local who=$1 vars=() run=()
	shift
	while [ "$1" != -- ]; do
		vars+=("$1")
		shift
	done
	shift
	case $who in
	user) ;;
	*-*)
		vars+=("REX_SERVER=$server" "REX_BLOCK=block:$who")
		# shellcheck disable=SC2016
		run=(/bin/bash -c 'lease=$(sed "s/\"pid\":[0-9]*/\"pid\":$$/" "$1") && printf "%s\n" "$lease" >"$1" && shift && "$@"; exit $?' lease "$dir/state/leases/$who.json")
		;;
	*) run=("$dir/bin/$who") ;;
	esac
	code=0
	: >"$dir/out"
	${asks:-:} | ${run[@]+"${run[@]}"} env -i HOME="$dir/home" PATH=/usr/bin:/bin XDG_CONFIG_HOME="$dir/home/.config" COREX_HOME="$dir/state" \
		COREX_NO_DESKTOP=1 COREX_REX="$dir/rex" COREX_AMQ="$dir/amq" ME_HUB="$dir/hub" ${vars[@]+"${vars[@]}"} "$corex" "$@" >"$dir/out" 2>&1 || code=$?
	out=$(<"$dir/out")
}

# answered ID: waits until the command that runs answered request ID, for 20
# seconds at most: on a busy machine corex takes long to start.
# shellcheck disable=SC2329 # lists runs it
answered() {
	local n
	for ((n = 0; n < 200; n++)); do
		grep -q "\"id\":$1," "$dir/out" && return
		sleep 0.1
	done
	return 0
}

# shellcheck disable=SC2329 # corex_as runs it, as $asks
# An ACP client that lists its sessions once initialize was answered.
lists() {
	echo '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":2,"capabilities":{},"info":{"name":"check","version":"0"}}}'
	answered 1
	echo '{"jsonrpc":"2.0","id":2,"method":"session/list","params":{}}'
	answered 2
}

# serves WANT LABEL WHO [NAME=VALUE...] -- [FLAG]: corex acp started by WHO
# answers a client's session/list when WANT is "served", and otherwise refuses
# it for the reason WANT; initialize is answered either way.
serves() {
	local want=$1 label=$2 as=() asks=lists answer
	shift 2
	while [ "$1" != -- ]; do
		as+=("$1")
		shift
	done
	shift
	corex_as "${as[@]}" -- acp "$@"
	answer=$(grep '"id":2' <<<"$out" || true)
	label="$label: acp ${*:-without the flag}"
	if [ "$code" != 0 ] || [[ $out != *'"protocolVersion":2'* ]]; then
		fail "acp answers initialize: $label: exit $code: $out"
	elif [ "$want" = served ] && [[ $answer == *'"result":{"sessions":[]'* ]]; then
		ok "served: $label"
	elif [ "$want" != served ] && [[ $answer == *'"code":"guard_denied"'* && $answer == *"\"reason\":\"$want\""* ]]; then
		ok "refused ($want): $label"
	else
		fail "$want: $label: $out"
	fi
}

# refused LABEL REASON: the last corex_as was refused by the guard.
refused() {
	if [ "$code" = 6 ] && [[ $out == *'"code":"guard_denied"'* && $out == *"\"reason\":\"$2\""* ]]; then
		ok "refused ($2): $1"
	else
		fail "refused ($2): $1: exit $code: $out"
	fi
}

# denied LABEL: the last corex_as was refused by Authorize (exit 3,
# permission_denied, reason refused): the caller is no seat of that Hub.
denied() {
	if [ "$code" = 3 ] && [[ $out == *'"code":"permission_denied"'* && $out == *'"reason":"refused"'* ]]; then
		ok "denied (refused): $1"
	else
		fail "denied (refused): $1: exit $code: $out"
	fi
}

# passed LABEL: the last corex_as got past the guard, whatever came of it.
passed() {
	if [ "$code" != 6 ] && [[ $out == *'"v":2'* && $out != *guard_denied* ]]; then
		ok "admitted: $1"
	else
		fail "admitted: $1: exit $code: $out"
	fi
}

# each LIST FILE WHO CHECK LABEL [NAME=VALUE...]: WHO runs every command in
# FILE; CHECK (passed, or refused with $reason) judges it.
each() {
	local list=$1 who=$2 check=$3 label=$4 line
	shift 4
	while read -r line; do
		# shellcheck disable=SC2086
		corex_as "$who" "$@" -- $line
		"$check" "$label: $line" "${reason:-}"
	done <"$list"
}

# The commands of the Operator's, and the user's own settings, which are the
# user's shell's alone (cli.TierUser).
operator_cmds() {
	each "$dir/operator.cmds" "$@"
}
settings_cmds() {
	each "$dir/settings.cmds" "$@"
}

files() {
	find "$dir/state" "$dir/hub" "$dir/home" -type f -exec shasum -a 256 {} + | sort -k 2
}

# fenced LABEL REASON KIND WHO [NAME=VALUE...] -- ARGS: the launch of KIND is
# made by WHO, and runs ARGS under its bootstrap, which is refused for REASON;
# the result is in $code and $out.
fenced() {
	local label=$1 want=$2 kind=$3 as=()
	shift 3
	while [ "$1" != -- ]; do
		as+=("$1")
		shift
	done
	shift
	corex_as "${as[@]}" -- __internal fence-exec "$kind" "tok-$kind" -- "$corex" "$@"
	refused "under the $kind launch: $label" "$want"
}

orphaned() {
	dir=$1 failed=0
	corex=$dir/corex
	fence=$dir/fence/corex-fence-$(id -u)

	# corex takes this process for the user once what started it is no longer
	# above it, so no refusal below is for that.
	for _ in $(seq 50); do
		corex_as user -- hub add "$dir/hub" --dry-run
		[ "$code" = 0 ] && break
		sleep 0.1
	done
	[ "$code" = 0 ] || { fail "this process is not taken for the user (is an agent above it?): exit $code: $out"; return 1; }

	echo "== an endpoint's seat"
	# The user registers an endpoint of the Hub; a seat of the Hub binds a
	# process to it, and that process and everything under it speaks for the
	# Hub: admitted the Operator's commands, refused the user's own settings.
	# The binding is a child of this shell, so the checks that come after are
	# this shell's own again.
	mkdir -p "$dir/hub-other"
	corex_as user -- endpoint register notes --hub "$dir/hub" --notify all
	[ "$code" = 0 ] && ok "admitted: the user registers an endpoint" || fail "admitted: the user registers an endpoint: exit $code: $out"
	corex_as claude-01 -- endpoint register notes --hub "$dir/hub"
	refused "an agent registers an endpoint" user_only
	rm -f "$dir/seat.pid" "$dir/seat.failed"
	(
		while [ ! -s "$dir/seat.pid" ]; do sleep 0.05; done
		seat_pid=$(<"$dir/seat.pid")
		corex_as user -- endpoint open notes --hub "$dir/hub" --pid "$seat_pid"
		[ "$code" = 0 ] && ok "admitted: the user binds a process to the endpoint" || fail "admitted: the user binds a process to the endpoint: exit $code: $out"
		# This shell and every command under it are channel:notes now.
		corex_as user -- hub notify --ref timer:2 --event-id seat --dry-run
		passed "the endpoint's seat: hub notify"
		corex_as user -- epic list
		passed "the endpoint's seat: epic list"
		corex_as user -- trust grant "$dir/hub" --dry-run
		refused "the endpoint's seat: the user's own settings" user_only
		# Another Hub's endpoint is no seat of this one's.
		corex_as user -- endpoint open other --hub "$dir/hub-other"
		denied "the seat binds another Hub's endpoint"
		# Closing the binding ends the seat: the same process is refused, not
		# the user's own shell, while it lives.
		corex_as user -- endpoint close notes --hub "$dir/hub"
		[ "$code" = 0 ] && ok "admitted: the seat closes its Hub's binding" || fail "admitted: the seat closes its Hub's binding: exit $code: $out"
		corex_as user -- trust grant "$dir/hub" --dry-run
		refused "after the close, the same process" user_only
		echo "$failed" >"$dir/seat.failed"
	) &
	echo $! >"$dir/seat.pid"
	wait $!
	failed=$(<"$dir/seat.failed")

	echo "== who passes the gate"
	# The user's shell runs the Operator's commands and the user's settings.
	operator_cmds user passed "the user"
	settings_cmds user passed "the user"
	# Every agent corex admits runs the Operator's commands, and none of the
	# user's settings.
	for who in claude-01 codex-02 agy; do
		operator_cmds "$who" passed "$who"
		reason=user_only settings_cmds "$who" refused "$who"
	done
	# An agent corex refuses is refused the user's settings for the same
	# reason: the gate that decides is the one that comes first.
	files >"$dir/before"
	reason=delegated operator_cmds claude-04 refused "a personal agent recorded delegated"
	reason=user_only settings_cmds claude-04 refused "a personal agent recorded delegated"
	reason=operator_only operator_cmds claude-05 refused "an Epic's lead"
	reason=user_only settings_cmds claude-05 refused "an Epic's lead"
	reason=operator_only operator_cmds codex-06 refused "an Epic's reviewer"
	reason=user_only settings_cmds codex-06 refused "an Epic's reviewer"
	reason=operator_only operator_cmds claude refused "a claude -p in the lead's pane" CLAUDE_CODE_SESSION_ID=nested REX_BLOCK=block:claude-05
	reason=user_only settings_cmds claude refused "a claude -p in the lead's pane" CLAUDE_CODE_SESSION_ID=nested REX_BLOCK=block:claude-05

	echo "== an Epic's agents read their own Epic"
	corex_as claude-05 -- epic show
	passed "the lead: epic show"
	corex_as codex-06 -- epic show
	refused "a reviewer: epic show" operator_only
	for h in claude-05 codex-06; do
		corex_as $h -- epic grant
		[ "$code" = 0 ] && ok "admitted: $h: epic grant" || fail "admitted: $h: epic grant: exit $code: $out"
	done
	# Under the launch that is the Epic's own agent, the lead reads its own Epic
	# and its grant: Rule 0 admits an Epic's own agent for its own Epic, and
	# nothing else. The lease names this process, as the hook's names the agent
	# it adopted.
	own_launch() {
		local want=$1 label=$2
		shift 2
		corex_as user -- __internal fence-exec epic claude-05 -- /bin/sh -c 'st=$1 d=$2 srv=$3 cx=$4 && shift 4 && f="$st/leases/claude-05.json" && sed "s/\"pid\":[0-9]*/\"pid\":$$/" "$f" >"$f.new" && mv "$f.new" "$f" && env -i HOME="$d/home" PATH=/usr/bin:/bin COREX_HOME="$st" COREX_REX="$d/rex" COREX_AMQ="$d/amq" COREX_NO_DESKTOP=1 ME_HUB="$d/hub" REX_SERVER="$srv" REX_BLOCK=block:claude-05 "$cx" "$@"; exit $?' sh "$dir/state" "$dir" "$server" "$corex" "$@"
		case $want in
		passed) passed "under the lead's own launch: $label" ;;
		cross_epic)
			if [ "$code" = 3 ] && [[ $out == *'"code":"permission_denied"'* && $out == *'"reason":"cross_epic"'* ]]; then
				ok "refused (cross_epic): under the lead's own launch: $label"
			else
				fail "refused (cross_epic): under the lead's own launch: $label: exit $code: $out"
			fi
			;;
		*) refused "under the lead's own launch: $label" "$want" ;;
		esac
	}
	own_launch passed "epic show" epic show "$session"
	own_launch passed "epic grant" epic grant "$session"
	own_launch cross_epic "epic show of another session" epic show "$home"
	own_launch execution_fence "epic list" epic list

	echo "== Rule 0: the execution plane's launch"
	for kind in epic summon revive; do
		fenced "epic list" execution_fence $kind user -- epic list
		fenced "logs show" execution_fence $kind user -- logs show --tail 1
		fenced "hub send" execution_fence $kind user -- hub send "$session" --body hi --dry-run
		fenced "the user's own settings" user_only $kind user -- trust grant "$dir/hub" --dry-run
		fenced "install setup" user_only $kind user -- install setup --dry-run
		fenced "with the launch's id as the session" execution_fence $kind user -- epic show "$session"
		fenced "epic list as an agent's shell" execution_fence $kind claude-01 -- epic list
	done
	# A process under the launch, with nothing of the launch's environment.
	corex_as user -- __internal fence-exec summon tok-shell -- /bin/sh -c 'env -i PATH=/usr/bin:/bin COREX_HOME="$1" COREX_REX="$2" COREX_AMQ="$3" COREX_NO_DESKTOP=1 ME_HUB="$4" "$5" epic list; exit $?' sh "$dir/state" "$dir/rex" "$dir/amq" "$dir/hub" "$corex"
	refused "env -i under the launch: epic list" execution_fence
	# A copy of the state directory, holding the personal agent claude-01's
	# record with its lease naming the launch's own pid, which the launch then
	# runs under: the fence still comes first.
	corex_as user -- __internal fence-exec epic tok-forged -- /bin/sh -c 'sed "s/\"pid\":[0-9]*/\"pid\":$$/" "$1/leases/claude-01.json" >"$2/leases/claude-01.json" && env -i PATH=/usr/bin:/bin COREX_HOME="$2" COREX_REX="$3" COREX_AMQ="$4" COREX_NO_DESKTOP=1 ME_HUB="$5" REX_SERVER="$6" REX_BLOCK=block:claude-01 "$7" epic list; exit $?' sh "$dir/state" "$dir/forged" "$dir/rex" "$dir/amq" "$dir/hub" "$server" "$corex"
	refused "a forged personal agent of its own pid under the launch" execution_fence
	# The launch is recorded by pid and start time, in the per-user registry
	# no variable names.
	ls "$fence" >/dev/null 2>&1 || fail "no fence registry at $fence"
	grep -l '"kind":"summon","id":"tok-summon"' "$fence"/*.json >/dev/null || fail "the summon launch is not in $fence"
	grep -l '"kind":"epic","id":"tok-epic"' "$fence"/*.json >/dev/null || fail "the epic launch is not in $fence"
	ok "the launch is recorded in $fence"
	# A launch of no known kind starts nothing.
	code=0
	out=$(env -i PATH=/usr/bin:/bin COREX_HOME="$dir/state" COREX_NO_DESKTOP=1 "$corex" __internal fence-exec nope x -- /bin/true 2>&1) || code=$?
	[ "$code" != 0 ] && ok "an unknown launch kind starts nothing" || fail "an unknown launch kind starts nothing: exit $code: $out"

	echo "== who corex acp serves"
	for h in user claude-01 codex-02 agy; do
		serves served "$h" $h --
		serves served "$h" $h -- --dangerously-skip-permissions
	done
	serves operator_only "an Epic's lead" claude-05 --
	serves operator_only "an Epic's reviewer" codex-06 --
	serves operator_only "a claude -p in the lead's pane" claude CLAUDE_CODE_SESSION_ID=nested REX_BLOCK=block:claude-05 --
	# Under a launch, --dangerously-skip-permissions takes no one for the user.
	asks=lists
	corex_as user -- __internal fence-exec epic tok-acp -- /bin/sh -c 'COREX_HOME="$1" COREX_NO_DESKTOP=1 "$2" acp --dangerously-skip-permissions' sh "$dir/state" "$corex"
	asks=
	answer=$(grep '"id":2' <<<"$out" || true)
	if [[ $out == *'"protocolVersion":2'* && $answer == *'"code":"guard_denied"'* && $answer == *'"reason":"execution_fence"'* ]]; then
		ok "refused (execution_fence): acp under a launch, --dangerously-skip-permissions"
	else
		fail "refused (execution_fence): acp under a launch, --dangerously-skip-permissions: exit $code: $out"
	fi

	files >"$dir/after"
	# An Epic agent's refused change keeps a row in its Hub's inbox, a lease
	# above names each command's own process, and a read takes a lock file.
	if diff <(grep -vE '/leases/|\.lock$|/hub-inbox/|/hub/' "$dir/before") <(grep -vE '/leases/|\.lock$|/hub-inbox/|/hub/' "$dir/after"); then
		ok "no refused command changed a file"
	else
		fail "a refused command changed the files above"
	fi
	return "$failed"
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
dir=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/corex-caller-fence.XXXXXX")" && pwd -P)
trap 'rm -rf "$dir"' EXIT
mkdir -p "$dir/home" "$dir/hub" "$dir/fence" "$dir/bin" "$dir/stand-in"

# The commands of the Operator's, and the user's own settings (cli.TierUser).
cat >"$dir/operator.cmds" <<EOF
hub notify --ref timer:1 --event-id check --dry-run
logs show --tail 1
logs export --out $dir/export.zip --dry-run
stream panel --session $session
epic list
hub send $session --body hi --dry-run
EOF
cat >"$dir/settings.cmds" <<EOF
trust grant $dir/hub --dry-run
trust revoke $dir/hub --dry-run
trust root add $dir/hub --dry-run
trust root remove $dir/hub --dry-run
hub add $dir/hub --dry-run
hub remove $dir/hub --dry-run
install setup --dry-run
install remove --dry-run
EOF

# FenceRoot is where corex keeps its per-user fence registry (/tmp when
# released).
build() { (cd "$1" && go build -ldflags "-X github.com/loaful/corex/internal/app.FenceRoot=$dir/fence" -o "$2" ./cmd/corex); }
build "$root" "$dir/corex"

# A harness no hook adopted, as the process tree shows one: any binary of its
# name that runs its arguments as a child.
cat >"$dir/stand-in/main.go" <<'GO'
package main

import (
	"errors"
	"os"
	"os/exec"
)

func main() {
	c := exec.Command(os.Args[1], os.Args[2:]...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := c.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		os.Exit(exit.ExitCode())
	}
	if err != nil {
		panic(err)
	}
}
GO
(cd "$dir/stand-in" && GO111MODULE=off go build -o "$dir/bin/agy" main.go)
cp "$dir/bin/agy" "$dir/bin/claude"
cp "$dir/bin/agy" "$dir/bin/codex"

cat >"$dir/rex" <<EOF
#!/bin/sh
case "\$*" in
*whoami*) echo '{"instance_id":"i-1","endpoint":"$server"}' ;;
*) exit 1 ;;
esac
EOF
printf '#!/bin/sh\nexit 1\n' >"$dir/amq"
chmod +x "$dir/rex" "$dir/amq"

# One open Epic of the Hub with its grant, its lead, and a reviewer; the Hub's
# session with a personal agent, and one recorded delegated; a standalone agent.
ext=$dir/state/amq-root/extensions/corex
at=2026-01-01T00:00:00Z
key="$server|$dir/hub"
in_session() { echo "$ext/sessions/${1/:/_}"; }
mkdir -p "$ext/links" "$dir/state/identities" "$dir/state/leases" "$(in_session "$session")" "$(in_session "$home")"
printf 'GOAL: check who may call\n' >"$dir/goal.md"
cat >"$ext/links/check.json" <<EOF
{"hub":"$key","personal":{"server":"","session_id":""},"epic":{"server":"$server","session_id":"$session"},"created_at":"$at"}
EOF
cat >"$(in_session "$session")/lifecycle.json" <<EOF
{"session_id":"$session","server":"$server","hub":"$key","name":"check-epic","state":"opened","opened_at":"$at","updated_at":"$at"}
EOF
cat >"$(in_session "$session")/policy.json" <<EOF
{"kind":"epic","session_id":"$session","server":"$server","lead_role":"implementer","lead_handle":"claude-05","created_at":"$at"}
EOF
contract_sha=$(shasum -a 256 "$dir/goal.md" | cut -d ' ' -f 1)
cat >"$(in_session "$session")/grant.json" <<EOF
{"asked":"run it","relayed_by":"user","relayed_role":"user","relayed_at":"$at","session_id":"$session","contract":"$dir/goal.md","contract_sha256":"$contract_sha"}
EOF
# Its readable form, as store.Grant.Markdown writes it: the chain compares them.
cat >"$(in_session "$session")/grant.md" <<EOF
# Grant for Epic session $session

- relayed_by: user (user)
- relayed_at: $at
- contract: $dir/goal.md
- contract_sha256: $contract_sha
- recorded_by: corex (read-only; written once when the Epic opened)

## The user's words, relayed verbatim

> run it

## Contract

Run the goal contract at $dir/goal.md; its SHA-256 when the Epic opened was $contract_sha.
EOF
cat >"$(in_session "$home")/policy.json" <<EOF
{"kind":"hub","session_id":"$home","server":"$server","hub_key":"$key","created_at":"$at"}
EOF

# agent HANDLE ROLE SESSION DELEGATED: a live agent in the pane block:HANDLE;
# corex_as names its process. A record an earlier version marked delegated
# keeps the bit in its identity, and is never the Operator's.
agent() {
	cat >"$dir/state/identities/$1.json" <<EOF
{"handle":"$1","kind":"${1%-*}","role":"$2","cwd":"$dir/hub","fence":{"server":"$server","session_id":"$3"}$5}
EOF
	cat >"$dir/state/leases/$1.json" <<EOF
{"handle":"$1","server":"$server","session_id":"$3","window_id":"window:$1","block_id":"block:$1","incarnation":{"pid":1073741808},"acquired_at":"$at","epoch":1}
EOF
}
agent claude-01 personal "$home" false ""
agent codex-02 "" "$plain" false ""
agent claude-04 personal "$home" true ',"delegated":true'
agent claude-05 implementer "$session" false ""
agent codex-06 reviewer "$session" false ""
# A copy of it all, for the forged state a launch is handed below.
cp -R "$dir/state" "$dir/forged"

# The subshell ends at once, which leaves its child to init.
(env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin /bin/bash "$self" --orphaned "$dir" </dev/null >"$dir/log" 2>&1 &)
for _ in $(seq 1200); do
	[ -e "$dir/rc" ] && break
	sleep 0.1
done
cat "$dir/log"
if [ ! -e "$dir/rc" ]; then
	kill "$(cat "$dir/pid")" 2>/dev/null || true
	echo "FAIL: the checks did not end within two minutes"
	exit 1
fi
rc=$(cat "$dir/rc")
if [ "$rc" = 0 ]; then
	echo "PASS: the execution plane is fenced, and the gate admits the user and their agents"
else
	echo "FAIL: see above"
fi
exit "$rc"
