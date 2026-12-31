#!/usr/bin/env bash
# Shared TLC plumbing for the formal/* check.sh suites.
#
# Sourced by each suite's check.sh after it sets script_dir. It resolves a Java
# runtime and tla2tools.jar, picks the fingerprint set that runtime can run,
# runs one TLC invocation under a wall-clock budget, and runs a set of jobs in
# a bounded parallel pool with one summary row each.
#
# Resolution order for Java: JAVA_BIN when set, else the highest major version
# among the known installs and the java on PATH. TLC 2.19's MSBDiskFPSet (the
# default) is used on Java 25 and newer; older runtimes get OffHeapDiskFPSet
# with direct memory divided across the pool (TLC_DIRECT_MB, or 2 GiB / pool
# width, at least 256 MiB), because MSBDiskFPSet's post-check collision
# estimate throws ArithmeticException on some Java 21 builds.
#
# Jobs: tlc_job <label> <spec.tla> <cfg> <workers> <timeout-sec> registers one
# invocation and prints nothing; it sets TLC_JOB_ID to an internal id unique to
# this run. Callers pass the ids to tlc_pool or tlc_run_jobs. The display label
# is only for the summary row: two configs whose files share a basename are
# still distinct jobs with distinct output and result files. Jobs are plain
# positional arguments, so a path may contain spaces, pipes, or anything else.
#
# Portability: the scripts run under the stock macOS /bin/bash (3.2) as well as
# bash 5. Bash 3.2 has no associative arrays, and under `set -u` expanding an
# empty array ("${a[@]}") is an error, so the pool keeps explicit counts and
# never expands an array that may be empty.
#
# Functions:
#   tlc_init <suite-dir>   resolve the runtime; set TLC_JAVA, TLC_JAR,
#                          TLC_JAVA_MAJOR, TLC_FPSET, TLC_TMP, TLC_CPUS, and
#                          reset the job table
#   tlc_cleanup            stop anything still running and remove TLC_TMP
#                          (call from an EXIT trap)
#   tlc_abort <code>       tlc_cleanup and exit <code> (INT/TERM trap)
#   tlc_job <label> <spec> <cfg> <workers> <timeout-sec>
#                          register a job; set TLC_JOB_ID
#   tlc_run_jobs <max> <id>...
#                          run the jobs, at most <max> at once, and print one
#                          summary row per job in id order
#   tlc_pool <max> <id>...
#                          tlc_run_jobs, then print the failure detail of every
#                          job that did not pass and return the exit status of
#                          the first such job (0 when all passed)
#   tlc_result <id>        read that job's result into tlc_verdict (pass |
#                          violation | error | timeout), tlc_rc, tlc_seconds,
#                          tlc_distinct, tlc_generated, tlc_violated
#   tlc_row <id>           print the summary row for that job's result
#   tlc_fail_detail <id>   print the failure lines of that job's output

tlc_java_major() {
	local v
	v="$("$1" -version 2>&1 | sed -n 's/.*version "\([0-9][0-9]*\)[^"]*".*/\1/p' | head -n 1)"
	case "$v" in
	1) printf '8\n' ;;
	"") printf '' ;;
	*) printf '%s\n' "$v" ;;
	esac
}

tlc_is_jar() {
	local p="$1"
	[ -f "$p" ] || return 1
	if [ -L "$p" ]; then
		case "$(readlink "$p" 2>/dev/null || true)" in
		*/mise|mise) return 1 ;;
		esac
	fi
	[ "$(LC_ALL=C head -c 2 "$p" 2>/dev/null || true)" = "PK" ]
}

tlc_resolve_java() {
	local cand major best="" best_major=0
	if [ -n "${JAVA_BIN:-}" ] && [ -x "$JAVA_BIN" ] && "$JAVA_BIN" -version >/dev/null 2>&1; then
		printf '%s\n' "$JAVA_BIN"
		return 0
	fi
	for cand in \
		"$HOME"/.local/share/mise/installs/java/*/bin/java \
		"$HOME/.sdkman/candidates/java/current/bin/java" \
		/opt/homebrew/opt/openjdk/bin/java \
		/usr/local/opt/openjdk/bin/java \
		"$(command -v java 2>/dev/null || true)"; do
		[ -n "$cand" ] && [ -x "$cand" ] || continue
		major="$(tlc_java_major "$cand")"
		[ -n "$major" ] || continue
		if [ "$major" -gt "$best_major" ]; then
			best="$cand"
			best_major="$major"
		fi
	done
	[ -n "$best" ] || return 1
	printf '%s\n' "$best"
}

tlc_resolve_jar() {
	local cand
	if [ -n "${TLA2TOOLS_JAR:-}" ] && tlc_is_jar "$TLA2TOOLS_JAR"; then
		printf '%s\n' "$TLA2TOOLS_JAR"
		return 0
	fi
	for cand in \
		"$HOME/.local/share/mise/installs/http-tla2tools/latest/tla2tools.jar" \
		"$HOME/.local/share/mise/shims/tla2tools.jar" \
		/opt/homebrew/opt/tlaplus/libexec/tla2tools.jar \
		/usr/local/opt/tlaplus/libexec/tla2tools.jar; do
		if tlc_is_jar "$cand"; then
			printf '%s\n' "$cand"
			return 0
		fi
	done
	return 1
}

tlc_cpus() {
	if command -v sysctl >/dev/null 2>&1; then
		sysctl -n hw.ncpu 2>/dev/null && return 0
	fi
	if command -v nproc >/dev/null 2>&1; then
		nproc 2>/dev/null && return 0
	fi
	getconf _NPROCESSORS_ONLN 2>/dev/null || printf '4\n'
}

# tlc_now: seconds, fractional when the shell provides EPOCHREALTIME.
tlc_now() {
	if [ -n "${EPOCHREALTIME:-}" ]; then
		printf '%s\n' "$EPOCHREALTIME"
	else
		date +%s
	fi
}

tlc_elapsed() {
	awk -v a="$1" -v b="$2" 'BEGIN { printf "%.1f\n", b - a }'
}

# tlc_after <a> <b>: true when a >= b (fractional seconds).
tlc_after() {
	awk -v a="$1" -v b="$2" 'BEGIN { exit !(a >= b) }'
}

# tlc_init <suite-dir>
tlc_init() {
	TLC_SUITE_DIR="$1"
	TLC_JAVA="$(tlc_resolve_java)" || {
		printf 'error: no usable Java runtime found (set JAVA_BIN or install OpenJDK)\n' >&2
		exit 2
	}
	TLC_JAR="$(tlc_resolve_jar)" || {
		printf 'error: tla2tools.jar not found (set TLA2TOOLS_JAR or install TLA+ tools)\n' >&2
		exit 2
	}
	TLC_JAVA_MAJOR="$(tlc_java_major "$TLC_JAVA")"
	if [ -n "$TLC_JAVA_MAJOR" ] && [ "$TLC_JAVA_MAJOR" -ge 25 ]; then
		TLC_FPSET="msb"
	else
		TLC_FPSET="offheap"
	fi
	TLC_CPUS="$(tlc_cpus)"
	case "$TLC_CPUS" in '' | *[!0-9]*) TLC_CPUS=4 ;; esac
	[ "$TLC_CPUS" -lt 1 ] && TLC_CPUS=1
	# TLC opens its -config path through a normalizing file lookup that fails
	# on a doubled separator, and TMPDIR carries a trailing slash on macOS.
	local tmp_base="${TMPDIR:-/tmp}"
	tmp_base="${tmp_base%/}"
	[ -n "$tmp_base" ] || tmp_base="/"
	TLC_TMP="$(mktemp -d "$tmp_base/tlc-suite.XXXXXX")"
	TLC_JOB_N=0
	: "${TLC_DIRECT_MB:=}"
}

# tlc_tree_pids <pid>: print <pid> and every descendant, one per line.
# pgrep -P walks the tree (macOS and Linux), so a shell wrapper used as
# JAVA_BIN and anything it spawns are found with it.
tlc_tree_pids() {
	local pid="$1" child
	[ -n "$pid" ] || return 0
	printf '%s\n' "$pid"
	if command -v pgrep >/dev/null 2>&1; then
		for child in $(pgrep -P "$pid" 2>/dev/null || true); do
			tlc_tree_pids "$child"
		done
	fi
}

# tlc_terminate <pid>: TERM the process tree, wait up to 3s, then KILL.
# The tree is walked once before the first signal: a descendant that ignores
# TERM and is reparented when its parent exits is no longer under <pid>, so
# the second pass alone would miss it. The snapshot is signalled again on the
# escalation, together with anything new that still hangs off <pid>.
tlc_terminate() {
	local pid="$1" n=0 p snap later
	[ -n "$pid" ] || return 0
	snap="$(tlc_tree_pids "$pid" | tr '\n' ' ')"
	for p in $snap; do
		kill -TERM "$p" 2>/dev/null || true
	done
	while kill -0 "$pid" 2>/dev/null && [ "$n" -lt 30 ]; do
		sleep 0.1
		n=$((n + 1))
	done
	later="$(tlc_tree_pids "$pid" | tr '\n' ' ')"
	for p in $snap $later; do
		kill -KILL "$p" 2>/dev/null || true
	done
}

# tlc_stop_running: stop every run still alive (pid files left in TLC_TMP).
tlc_stop_running() {
	local f pid any=0
	for f in "$TLC_TMP"/pid-*; do
		[ -f "$f" ] || continue
		any=1
		pid="$(cat "$f" 2>/dev/null || true)"
		[ -n "$pid" ] && tlc_terminate "$pid"
	done
	if [ "$any" = "1" ]; then
		sleep 0.2
	fi
}

tlc_cleanup() {
	if [ -n "${TLC_TMP:-}" ] && [ -d "$TLC_TMP" ]; then
		tlc_stop_running
		rm -rf "$TLC_TMP"
	fi
}

# tlc_abort <code>: stop the jobs, clean up, and exit with <code>. A signal
# trap that only cleaned up would let the suite keep running without its
# workspace.
tlc_abort() {
	local code="${1:-1}"
	trap - EXIT INT TERM
	tlc_cleanup
	exit "$code"
}

# tlc_job <label> <spec.tla> <cfg> <workers> <timeout-sec>
# Registers a job and sets TLC_JOB_ID. Returns 2 when a file is missing.
tlc_job() {
	local label="$1" spec="$2" cfg="$3" workers="$4" timeout_sec="$5" id
	if [ ! -f "$spec" ]; then
		printf 'error: TLC spec not found: %s\n' "$spec" >&2
		return 2
	fi
	if [ ! -f "$cfg" ]; then
		printf 'error: TLC config not found: %s\n' "$cfg" >&2
		return 2
	fi
	id="$TLC_JOB_N"
	TLC_JOB_N=$((id + 1))
	TLC_JOB_LABEL[$id]="$label"
	TLC_JOB_SPEC[$id]="$spec"
	TLC_JOB_CFG[$id]="$cfg"
	TLC_JOB_WORKERS[$id]="$workers"
	TLC_JOB_TIMEOUT[$id]="$timeout_sec"
	TLC_JOB_ID="$id"
	return 0
}

# tlc_run <id>: run one job. Called in the background by tlc_run_jobs; writes
# the result to $TLC_TMP/result-<id>, the TLC output to $TLC_TMP/out-<id>, and
# the TLC process id to $TLC_TMP/pid-<id> while it is alive.
tlc_run() {
	local id="$1"
	local label="${TLC_JOB_LABEL[$id]}" spec="${TLC_JOB_SPEC[$id]}" cfg="${TLC_JOB_CFG[$id]}"
	local workers="${TLC_JOB_WORKERS[$id]}" timeout_sec="${TLC_JOB_TIMEOUT[$id]}"
	local run_dir="$TLC_TMP/run-$id" java_tmp="$TLC_TMP/run-$id/tmp"
	local out="$TLC_TMP/out-$id" spec_base cfg_base jpid t0 t1 deadline rc=0 timedout=0
	local direct_mb="${TLC_DIRECT_MB:-2048}"
	mkdir -p "$run_dir" "$java_tmp"
	spec_base="$(basename "$spec")"
	cfg_base="$(basename "$cfg")"
	cp "$spec" "$run_dir/$spec_base"
	cp "$cfg" "$run_dir/$cfg_base"
	t0="$(tlc_now)"
	deadline="$(awk -v t="$t0" -v b="$timeout_sec" 'BEGIN { printf "%.3f", t + b }')"

	set -- "-XX:+UseParallelGC"
	if [ "$TLC_FPSET" != "msb" ]; then
		set -- "$@" "-XX:MaxDirectMemorySize=${direct_mb}m" "-Dtlc2.tool.fp.FPSet.impl=tlc2.tool.fp.OffHeapDiskFPSet"
	fi
	set -- "$@" "-Xmx${TLC_HEAP:-2g}" "-Djava.io.tmpdir=$java_tmp" "-cp" "$TLC_JAR" tlc2.TLC \
		"-workers" "$workers" "-metadir" "$run_dir/meta" "-cleanup" \
		"-config" "$run_dir/$cfg_base" "$run_dir/$spec_base"

	"$TLC_JAVA" "$@" >"$out" 2>&1 &
	jpid=$!
	printf '%s\n' "$jpid" >"$TLC_TMP/pid-$id"

	while kill -0 "$jpid" 2>/dev/null; do
		if tlc_after "$(tlc_now)" "$deadline"; then
			timedout=1
			break
		fi
		sleep 0.2
	done
	if [ "$timedout" = "1" ]; then
		tlc_terminate "$jpid"
	fi
	wait "$jpid" 2>/dev/null || rc=$?
	t1="$(tlc_now)"
	rm -f "$TLC_TMP/pid-$id"

	TLC_RESULT_SECONDS="$(tlc_elapsed "$t0" "$t1")"
	TLC_RESULT_DISTINCT="$(sed -n 's/.*, \([0-9][0-9]*\) distinct states found.*/\1/p' "$out" | tail -n 1)"
	TLC_RESULT_GENERATED="$(sed -n 's/^\([0-9][0-9]*\) states generated.*/\1/p' "$out" | tail -n 1)"
	TLC_RESULT_VIOLATED="$(sed -n -e 's/^\(Error: \)\{0,1\}Invariant \([A-Za-z0-9_]*\) is violated.*/\2/p' -e 's/^\(Error: \)\{0,1\}Action property \([A-Za-z0-9_]*\) is violated.*/\2/p' "$out" | head -n 1)"
	if [ "$timedout" = "1" ]; then
		TLC_RESULT_VERDICT="timeout"
		printf 'error: TLC exceeded the %ss budget for %s (state-space explosion); bound the config\n' \
			"$timeout_sec" "$label" >>"$out"
	elif grep -Eq '^(Error: )?(Invariant .* is violated|Action property .* is violated|Temporal properties were violated|Deadlock reached)' "$out"; then
		TLC_RESULT_VERDICT="violation"
	elif [ "$rc" -ne 0 ] || grep -Eq '^(Error:|TLC threw an unexpected exception|Fatal errors while parsing)' "$out"; then
		TLC_RESULT_VERDICT="error"
	elif grep -Fq 'Model checking completed. No error has been found.' "$out"; then
		TLC_RESULT_VERDICT="pass"
	else
		TLC_RESULT_VERDICT="error"
	fi
	rm -rf "$run_dir"
	printf '%s %s %s %s %s\n' "$TLC_RESULT_VERDICT" "$rc" "$TLC_RESULT_SECONDS" \
		"${TLC_RESULT_DISTINCT:-?}" "${TLC_RESULT_GENERATED:-?}" >"$TLC_TMP/result-$id"
	printf '%s\n' "${TLC_RESULT_VIOLATED:-}" >"$TLC_TMP/violated-$id"
}

# tlc_result <id>: read the job's result into the tlc_* variables.
tlc_result() {
	local id="$1"
	if [ ! -f "$TLC_TMP/result-$id" ]; then
		tlc_verdict="error"
		tlc_rc="?"
		tlc_seconds="?"
		tlc_distinct="?"
		tlc_generated="?"
		tlc_violated=""
		return 0
	fi
	read -r tlc_verdict tlc_rc tlc_seconds tlc_distinct tlc_generated <"$TLC_TMP/result-$id" || true
	tlc_violated=""
	if [ -f "$TLC_TMP/violated-$id" ]; then
		read -r tlc_violated <"$TLC_TMP/violated-$id" || true
	fi
	return 0
}

# tlc_row <id>: one summary row for that job.
tlc_row() {
	local id="$1"
	tlc_result "$id"
	printf '%-9s %-42s %7ss  %12s distinct  %12s generated\n' \
		"$tlc_verdict" "${TLC_JOB_LABEL[$id]}" "$tlc_seconds" "$tlc_distinct" "$tlc_generated"
}

# tlc_fail_detail <id>: the failure lines of a job's output, to stderr.
tlc_fail_detail() {
	local id="$1"
	tlc_result "$id"
	printf -- '--- %s: %s ---\n' "${TLC_JOB_LABEL[$id]}" "$tlc_verdict" >&2
	if [ -f "$TLC_TMP/out-$id" ]; then
		grep -E '^(Error:|Error: Invariant .* is violated|Invariant .* is violated|Error: Action property .* is violated|Action property .* is violated|Temporal properties were violated|Deadlock reached|error:|TLC threw an unexpected exception)' \
			"$TLC_TMP/out-$id" >&2 || tail -n 15 "$TLC_TMP/out-$id" >&2
	fi
}

# tlc_run_jobs <max-parallel> <id>...
#
# Runs the jobs, at most <max-parallel> at once, in the order given (the
# callers list the largest first so the pool does not tail off on the largest
# job), and prints one summary row per job in id order. A pool width below 1
# is raised to 1. It also splits the off-heap budget across the pool for the
# runtimes that take OffHeapDiskFPSet.
tlc_run_jobs() {
	[ "$#" -gt 0 ] || return 0
	local max="$1"
	shift
	[ "$#" -gt 0 ] || return 0
	local n="$#"
	[ "$max" -lt 1 ] && max=1
	# Off-heap: 2 GiB in total across the pool, at least 256 MiB each.
	if [ -z "${TLC_DIRECT_MB:-}" ]; then
		TLC_DIRECT_MB=$((2048 / max))
		[ "$TLC_DIRECT_MB" -lt 256 ] && TLC_DIRECT_MB=256
	fi

	local -a queue
	local k=0 id
	for id in "$@"; do
		queue[$k]="$id"
		k=$((k + 1))
	done

	local launched=0 done=0 i pid
	local -a run_pid
	while [ "$done" -lt "$n" ]; do
		while [ "$launched" -lt "$n" ] && [ $((launched - done)) -lt "$max" ]; do
			id="${queue[$launched]}"
			tlc_run "$id" &
			run_pid[$launched]=$!
			launched=$((launched + 1))
		done
		for ((i = 0; i < launched; i++)); do
			pid="${run_pid[$i]:-}"
			[ -n "$pid" ] || continue
			if ! kill -0 "$pid" 2>/dev/null; then
				wait "$pid" 2>/dev/null || true
				run_pid[$i]=""
				done=$((done + 1))
			fi
		done
		if [ "$done" -lt "$n" ]; then
			sleep 0.1
		fi
	done

	for id in "$@"; do
		tlc_row "$id"
	done
	return 0
}

# tlc_pool <max-parallel> <id>...
#
# tlc_run_jobs, then print the failure detail of every job that did not pass
# and return the exit status of the first such job: TLC's own exit status when
# it ran to a nonzero one, 1 for a timeout or a run without a status. The
# callers exit with that status, so a failing replay keeps the code a serial
# TLC invocation would have exited with.
tlc_pool() {
	[ "$#" -gt 0 ] || return 0
	local max="$1"
	shift
	[ "$#" -gt 0 ] || return 0
	tlc_run_jobs "$max" "$@"
	local id failed=0 status=0
	for id in "$@"; do
		tlc_result "$id"
		if [ "$tlc_verdict" != "pass" ]; then
			if [ "$failed" -eq 0 ]; then
				status="$tlc_rc"
				case "$tlc_rc" in
				'' | *[!0-9]*) status=1 ;;
			esac
				if [ "$tlc_verdict" = "timeout" ] || [ "$status" -eq 0 ]; then
					status=1
				fi
			fi
			failed=$((failed + 1))
			tlc_fail_detail "$id"
		fi
	done
	return "$status"
}
