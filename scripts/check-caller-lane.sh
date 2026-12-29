#!/bin/bash
# Checks who may call corex (docs/design.md, "The Operator") against a freshly
# built corex, run by real processes. A run from an agent's pane has that agent
# above it, so only an orphaned process (its parent is init) shows who is
# admitted: the checks run in one, with an environment built from nothing.
#
#   1. Who approves an amendment, and how the approval is recorded: the user,
#      the WeChat bridge, a harness corex has no record of, a standalone agent,
#      a personal agent.
#   2. Who passes the gate for every other command of the Operator's.
#   3. A run in the delegated lane (ME_LANE) with no agent on record is refused
#      a read, a send, and a hub notify, and changes no file.
#   4. Who `corex acp` serves, with and without --dangerously-skip-permissions.
#   5. Grant revisions the build before the one gate approved, through each of
#      its three routes, still verify; and that build reads a chain the new one
#      extended, so the old binary can be put back.
#
# Everything lives in a temporary directory: the installed corex, its state,
# the per-user registries, Rex, and LaunchAgents are neither read nor written.
set -euo pipefail

# The last commit whose approvals came through the human and approver gates.
base=63136428640468ce7b11a0cb94f6bbd2b88aab62

session=session:01a1eac4-f222-7d79-9291-9a8a86d39ec3
plain=session:01a1eac4-f222-7d79-9291-9a8a86d39ec5
home=session:01a1eac4-f222-7d79-9291-9a8a86d39ec6
server=unix:///caller.sock

# ---- The orphaned half: check-caller-lane.sh --orphaned <dir>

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

# passed LABEL: the last corex_as got past the guard, whatever came of it.
passed() {
	if [ "$code" != 6 ] && [[ $out == *'"v":2'* && $out != *guard_denied* ]]; then
		ok "admitted: $1"
	else
		fail "admitted: $1: exit $code: $out"
	fi
}

# propose: a new proposal on the grant's head, its number in $am and its
# digest in $sha.
propose() {
	proposals=$((proposals + 1))
	corex_as user -- epic amend "$session" --asked "also cover case $proposals" --op-id "check-$proposals"
	am=$(sed -n 's/.*"am_id":"\(am-[0-9]*\)".*/\1/p' <<<"$out")
	sha=$(sed -n 's/.*"proposal_sha256":"\([0-9a-f]*\)".*/\1/p' <<<"$out")
	[ "$code" = 0 ] && [ -n "$am" ] && [ -n "$sha" ] || { fail "a proposal: exit $code: $out"; return 1; }
}

approve=(epic amend approve)
# try WHO [NAME=VALUE...] -- FLAGS: WHO approves the pending proposal.
try() {
	local as=()
	while [ "$1" != -- ]; do
		as+=("$1")
		shift
	done
	shift
	corex_as "${as[@]}" -- "${approve[@]}" "$am" --expected-sha256 "$sha" "$@"
}

# approved LABEL VIA BY: the last try approved, recorded as VIA by BY (a
# handle, or null for the user); a new proposal follows.
approved() {
	local by=null
	[ "$3" = null ] || by="\"$3\""
	if [ "$code" = 0 ] && [[ $out == *"\"approved_via\":\"$2\",\"approved_by\":$by,"* ]]; then
		ok "approves as $2: $1"
	else
		fail "approves as $2: $1: exit $code: $out"
	fi
	propose
}

# chain LABEL REVISION: epic grant finds the chain intact at REVISION.
chain() {
	corex_as user -- epic grant "$session"
	if [ "$code" = 0 ] && [[ $out == *"\"revision\":$2,"* && $out == *'"chain_ok":true'* ]]; then
		ok "the chain verifies at r$2: $1"
	else
		fail "the chain verifies at r$2: $1: exit $code: $out"
	fi
}

files() {
	find "$dir/state" "$dir/hub" "$dir/home" -type f -exec shasum -a 256 {} + | sort -k 2
}

# ordinary WHO CHECK LABEL [NAME=VALUE...]: WHO runs each command but an
# approval that had a guard of its own before the one gate, and a read and a
# send of the Operator's; CHECK (passed, or refused with $reason) judges it.
ordinary() {
	local who=$1 check=$2 label=$3 line
	shift 3
	while read -r line; do
		# shellcheck disable=SC2086
		corex_as "$who" "$@" -- $line
		"$check" "$label: $line" "${reason:-}"
	done <<-END
		trust grant $dir/hub --dry-run
		trust revoke $dir/hub --dry-run
		trust root add $dir/hub --dry-run
		trust root remove $dir/hub --dry-run
		hub add $dir/hub --dry-run
		hub remove $dir/hub --dry-run
		hub notify --ref timer:1 --event-id check --dry-run
		install setup --dry-run
		install remove --dry-run
		logs show --tail 1
		logs export --out $dir/export.zip --dry-run
		stream panel --session $session
		epic list
		hub send $session --body hi --dry-run
	END
}

orphaned() {
	dir=$1 failed=0 proposals=0
	corex=$dir/corex

	# corex takes this process for the user once what started it is no longer
	# above it, so no refusal below is for that.
	for _ in $(seq 50); do
		corex_as user -- hub add "$dir/hub" --dry-run
		[ "$code" = 0 ] && break
		sleep 0.1
	done
	[ "$code" = 0 ] || { fail "this process is not taken for the user (is an agent above it?): exit $code: $out"; return 1; }

	echo "== the build before the one gate approves, by each of its routes"
	corex=$dir/corex-base
	propose
	try user --
	approved "the user's shell (base)" human_gate null
	try user -- --via her-weixin
	approved "the WeChat bridge (base)" owner_challenge null
	try claude-01 -- --asked yes
	approved "a personal agent (base)" attended_personal claude-01
	chain "read by the base" 4
	corex=$dir/corex
	chain "approved by the base, read by this build" 4

	echo "== who approves"
	local h flags
	for h in "claude CLAUDE_CODE_SESSION_ID=headless" "codex CODEX_THREAD_ID=headless" "agy"; do
		for flags in "" "--asked yes" "--via her-weixin" "--asked yes --via her-weixin"; do
			# shellcheck disable=SC2086
			try $h -- $flags
			refused "an unrecorded $h approves ${flags:-with no words}" operator_only
		done
	done
	try codex-02 --
	if [ "$code" = 2 ] && [[ $out == *'"code":"confirmation_required"'* ]]; then
		ok "asked for --asked: a standalone agent approves with no words"
	else
		fail "asked for --asked: a standalone agent approves with no words: exit $code: $out"
	fi
	try codex-02 -- --asked yes --via her-weixin
	[ "$code" = 2 ] && ok "a usage error: a standalone agent with the bridge's label" || fail "a usage error: a standalone agent with the bridge's label: exit $code: $out"
	for h in user claude codex agy; do
		for flags in "" "--asked yes" "--via her-weixin"; do
			# shellcheck disable=SC2086
			try "$h" ME_LANE=delegated -- $flags
			refused "$h with ME_LANE and no record approves ${flags:-with no words}" delegated
		done
	done
	try claude-04 -- --asked yes
	refused "a personal agent recorded delegated approves" delegated
	for h in claude-05 codex-06; do
		try $h -- --asked yes
		refused "an Epic's $h approves" operator_only
	done
	chain "after every refusal" 4
	try user --
	approved "the user's shell" human_gate null
	try user -- --via her-weixin
	approved "the WeChat bridge" owner_challenge null
	try codex-02 -- --asked yes
	approved "a standalone agent on the user's words" interactive_agent codex-02
	try claude-01 ME_LANE=delegated -- --asked yes
	approved "a personal agent that inherited ME_LANE" attended_personal claude-01
	chain "extended by this build" 8
	corex=$dir/corex-base
	chain "extended by this build, read by the base" 8
	corex=$dir/corex

	echo "== who passes the gate"
	ordinary user passed "the user"
	ordinary claude-01 passed "a personal agent"
	ordinary codex-02 passed "a standalone agent"
	ordinary agy passed "an unrecorded agy"

	echo "== who corex acp serves"
	local flag=--dangerously-skip-permissions
	for h in user claude-01 codex-02 agy; do
		serves served "$h" $h --
		serves served "$h" $h -- $flag
	done
	for h in user agy codex-02; do
		serves delegated "$h with ME_LANE" $h ME_LANE=delegated --
		serves served "$h with ME_LANE" $h ME_LANE=delegated -- $flag
	done
	for flags in "" $flag; do
		# shellcheck disable=SC2086
		{
			serves delegated "a personal agent recorded delegated" claude-04 -- $flags
			serves operator_only "an Epic's lead" claude-05 -- $flags
			serves operator_only "an Epic's reviewer" codex-06 -- $flags
			serves operator_only "a claude -p in the lead's pane" claude CLAUDE_CODE_SESSION_ID=nested REX_BLOCK=block:claude-05 -- $flags
		}
	done

	files >"$dir/before"
	reason=delegated
	ordinary claude-04 refused "a personal agent recorded delegated"
	reason=operator_only
	ordinary claude-05 refused "an Epic's lead"
	ordinary codex-06 refused "an Epic's reviewer"
	ordinary claude refused "a claude -p in the lead's pane" CLAUDE_CODE_SESSION_ID=nested REX_BLOCK=block:claude-05

	echo "== an Epic's agents read their own Epic"
	corex_as claude-05 -- epic show
	passed "the lead: epic show"
	corex_as codex-06 -- epic show
	refused "a reviewer: epic show" operator_only
	for h in claude-05 codex-06; do
		corex_as $h -- epic grant
		[ "$code" = 0 ] && ok "admitted: $h: epic grant" || fail "admitted: $h: epic grant: exit $code: $out"
	done

	echo "== a run in the delegated lane"
	reason=delegated
	ordinary user refused "a marked run" ME_LANE=delegated
	ordinary user refused "a misspelled marker" ME_LANE=1
	corex_as user ME_LANE=delegated -- hub inbox
	refused "a marked run: hub inbox" delegated
	corex_as user ME_LANE=delegated -- epic grant "$session"
	refused "a marked run: epic grant" delegated
	corex_as user ME_LANE=delegated -- hub send "$session" --body hi
	refused "a marked run: hub send" delegated
	corex_as user ME_LANE=delegated -- hub notify --ref timer:1 --event-id check
	refused "a marked run: hub notify" delegated

	files >"$dir/after"
	# An Epic agent's refused change keeps a row in its Hub's inbox, and a
	# lease above names each command's own process.
	if diff <(grep -vE '/leases/' "$dir/before") <(grep -vE '/leases/' "$dir/after"); then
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
dir=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/corex-caller-lane.XXXXXX")" && pwd -P)
trap 'rm -rf "$dir"' EXIT
mkdir -p "$dir/home" "$dir/hub" "$dir/fence" "$dir/base" "$dir/bin" "$dir/stand-in"

# A shallow clone, as CI's is, lacks it.
git -C "$root" cat-file -e "$base^{commit}" 2>/dev/null || git -C "$root" fetch -q --depth=1 origin "$base" || {
	echo "FAIL: commit $base, whose approvals this checks, is not in this clone: git fetch --unshallow"
	exit 1
}
git -C "$root" archive "$base" | tar -x -C "$dir/base"

# FenceRoot is where corex keeps its per-user registries (/tmp when released).
build() { (cd "$1" && go build -ldflags "-X github.com/loaful/corex/internal/app.FenceRoot=$dir/fence" -o "$2" ./cmd/corex); }
build "$root" "$dir/corex" &
new=$!
build "$dir/base" "$dir/corex-base"
wait "$new"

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
{"kind":"epic","session_id":"$session","server":"$server","lead_role":"implementer","lead_handle":"claude-05","delegated":true,"created_at":"$at"}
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
{"kind":"hub","session_id":"$home","server":"$server","hub_key":"$key","delegated":false,"created_at":"$at"}
EOF

# agent HANDLE ROLE SESSION DELEGATED: a live agent in the pane block:HANDLE;
# corex_as names its process.
agent() {
	cat >"$dir/state/identities/$1.json" <<EOF
{"handle":"$1","kind":"${1%-*}","role":"$2","delegated":$4,"cwd":"$dir/hub","fence":{"server":"$server","session_id":"$3"}}
EOF
	cat >"$dir/state/leases/$1.json" <<EOF
{"handle":"$1","server":"$server","session_id":"$3","window_id":"window:$1","block_id":"block:$1","incarnation":{"pid":1073741808},"acquired_at":"$at","epoch":1}
EOF
}
agent claude-01 personal "$home" false
agent codex-02 "" "$plain" false
agent claude-04 personal "$home" true
agent claude-05 implementer "$session" true
agent codex-06 reviewer "$session" true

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
	echo "PASS: one gate decides who calls corex, and only the user or an agent on record approves"
else
	echo "FAIL: see above"
fi
exit "$rc"
