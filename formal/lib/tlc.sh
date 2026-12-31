#!/usr/bin/env bash
# Shared TLC plumbing for the formal/* check.sh suites.
#
# Sourced by each suite's check.sh after it sets script_dir. It resolves a Java
# runtime and tla2tools.jar, picks the fingerprint set that runtime can run,
# runs one TLC invocation under a wall-clock budget, and runs a set of
# invocations in a bounded parallel pool with one summary row each.
#
# Resolution order for Java: JAVA_BIN when set, else the highest major version
# among the known installs and the java on PATH. TLC 2.19's MSBDiskFPSet (the
# default) is used on Java 25 and newer; older runtimes get OffHeapDiskFPSet
# with 2 GiB of direct memory, because MSBDiskFPSet's post-check collision
# estimate throws ArithmeticException on some Java 21 builds.
#
# Functions:
#   tlc_init <suite-dir>   resolve the runtime; set TLC_JAVA, TLC_JAR,
#                          TLC_JAVA_MAJOR, TLC_FPSET, TLC_TMP, TLC_CPUS
#   tlc_cleanup            remove TLC_TMP (call from an EXIT trap)
#   tlc_cpus               print the CPU count
#   tlc_now                print the current time in seconds (fractional when
#                          the shell has EPOCHREALTIME)
#   tlc_elapsed <t0> <t1>  print t1-t0 with one decimal
#   tlc_run <label> <spec.tla> <cfg> <out> <workers> <timeout-sec>
#                          run one config; set tlc_rc, tlc_verdict
#                          (pass|violation|error|timeout), tlc_seconds,
#                          tlc_distinct, tlc_generated, and write them to
#                          $TLC_TMP/result-<label>
#   tlc_result <label>     read that result back into the same variables
#   tlc_row <label>        print the summary row for the current result
#   tlc_run_jobs <max-parallel> <job>...
#                          job = label|spec|cfg|workers|timeout-sec; runs the
#                          jobs in the given order (the caller lists the
#                          largest first), never more than <max-parallel> at
#                          once, and prints one summary row per job in job
#                          order. Leaves each result in $TLC_TMP/result-<label>
#                          and each output in $TLC_TMP/out-<label>.
#   tlc_pool <max-parallel> <job>...
#                          tlc_run_jobs, then returns 1 (and prints the
#                          failure lines) when any job did not pass cleanly.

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
	# TLC opens its -config path through a normalizing file lookup that fails
	# on a doubled separator, and TMPDIR carries a trailing slash on macOS.
	local tmp_base="${TMPDIR:-/tmp}"
	tmp_base="${tmp_base%/}"
	[ -n "$tmp_base" ] || tmp_base="/"
	TLC_TMP="$(mktemp -d "$tmp_base/tlc-suite.XXXXXX")"
}

tlc_cleanup() {
	if [ -n "${TLC_TMP:-}" ] && [ -d "$TLC_TMP" ]; then
		rm -rf "$TLC_TMP"
	fi
}

# tlc_run <label> <spec.tla> <cfg> <out> <workers> <timeout-sec>
#
# Runs TLC on <spec.tla> with <cfg> in a private directory (its own
# java.io.tmpdir so concurrent invocations never collide over the extracted
# standard modules, and its own metadir), under a wall-clock budget, and
# writes the combined output to <out>. Sets tlc_rc, tlc_verdict
# (pass|violation|error|timeout), tlc_seconds, tlc_distinct, tlc_generated.
tlc_run() {
	local label="$1" spec="$2" cfg="$3" out="$4" workers="$5" timeout_sec="$6"
	local run_dir="$TLC_TMP/run-$label" java_tmp="$TLC_TMP/run-$label/tmp"
	local spec_base cfg_base jpid t0 t1 args rc=0 timedout=0 waited=0 budget
	mkdir -p "$run_dir" "$java_tmp"
	spec_base="$(basename "$spec")"
	cfg_base="$(basename "$cfg")"
	cp "$spec" "$run_dir/$spec_base"
	cp "$cfg" "$run_dir/$cfg_base"
	t0="$(tlc_now)"

	set -- "-XX:+UseParallelGC"
	if [ "$TLC_FPSET" != "msb" ]; then
		set -- "$@" "-XX:MaxDirectMemorySize=2g" "-Dtlc2.tool.fp.FPSet.impl=tlc2.tool.fp.OffHeapDiskFPSet"
	fi
	set -- "$@" "-Xmx${TLC_HEAP:-2g}" "-Djava.io.tmpdir=$java_tmp" "-cp" "$TLC_JAR" tlc2.TLC \
		"-workers" "$workers" "-metadir" "$run_dir/meta" "-cleanup" \
		"-config" "$run_dir/$cfg_base" "$run_dir/$spec_base"

	"$TLC_JAVA" "$@" >"$out" 2>&1 &
	jpid=$!
	# Poll rather than arm a watchdog subshell: a watchdog's sleep outlives a
	# killed subshell and would leave a process running after check.sh exits.
	budget=$((timeout_sec * 5))
	while kill -0 "$jpid" 2>/dev/null; do
		if [ "$waited" -ge "$budget" ]; then
			timedout=1
			break
		fi
		sleep 0.2
		waited=$((waited + 1))
	done
	if [ "$timedout" = "1" ]; then
		kill -TERM "$jpid" 2>/dev/null || true
		sleep 3
		kill -KILL "$jpid" 2>/dev/null || true
	fi
	wait "$jpid" 2>/dev/null || rc=$?
	t1="$(tlc_now)"
	tlc_rc="$rc"
	tlc_seconds="$(tlc_elapsed "$t0" "$t1")"
	tlc_distinct="$(sed -n 's/.*, \([0-9][0-9]*\) distinct states found.*/\1/p' "$out" | tail -n 1)"
	tlc_generated="$(sed -n 's/^\([0-9][0-9]*\) states generated.*/\1/p' "$out" | tail -n 1)"
	if [ "$timedout" = "1" ]; then
		tlc_verdict="timeout"
		printf 'error: TLC exceeded the %ss budget for %s (state-space explosion); bound the config\n' \
			"$timeout_sec" "$label" >>"$out"
	elif grep -Eq '^(Error: )?(Invariant .* is violated|Temporal properties were violated|Deadlock reached)' "$out"; then
		tlc_verdict="violation"
	elif [ "$rc" -ne 0 ] || grep -Eq '^(Error:|TLC threw an unexpected exception|Fatal errors while parsing)' "$out"; then
		tlc_verdict="error"
	elif grep -Fq 'Model checking completed. No error has been found.' "$out"; then
		tlc_verdict="pass"
	else
		tlc_verdict="error"
	fi
	rm -rf "$run_dir"
	printf '%s %s %s %s %s\n' "$tlc_verdict" "$tlc_rc" "$tlc_seconds" \
		"${tlc_distinct:-?}" "${tlc_generated:-?}" >"$TLC_TMP/result-$label"
}

# tlc_result <label>: read $TLC_TMP/result-<label> into the tlc_* variables.
tlc_result() {
	local label="$1"
	if [ ! -f "$TLC_TMP/result-$label" ]; then
		tlc_verdict="error"
		tlc_rc="?"
		tlc_seconds="?"
		tlc_distinct="?"
		tlc_generated="?"
		return 0
	fi
	read -r tlc_verdict tlc_rc tlc_seconds tlc_distinct tlc_generated <"$TLC_TMP/result-$label"
}

# tlc_row <label>: one summary row for the current tlc_* result.
tlc_row() {
	printf '%-9s %-42s %7ss  %12s distinct  %12s generated\n' \
		"$tlc_verdict" "$1" "$tlc_seconds" "$tlc_distinct" "$tlc_generated"
}

# tlc_fail_detail <label>: the failure lines of a job's output, to stderr.
tlc_fail_detail() {
	local label="$1"
	printf -- '--- %s: %s ---\n' "$label" "$tlc_verdict" >&2
	if [ -f "$TLC_TMP/out-$label" ]; then
		grep -E '^(Error:|Error: Invariant .* is violated|Invariant .* is violated|Temporal properties were violated|Deadlock reached|error:|TLC threw an unexpected exception)' \
			"$TLC_TMP/out-$label" >&2 || tail -n 15 "$TLC_TMP/out-$label" >&2
	fi
}

# tlc_run_jobs <max-parallel> <job>...
tlc_run_jobs() {
	local max="$1"
	shift
	local -a jobs=("$@") pids=() alive=()
	local n=${#jobs[@]} i=0 running=0 job label spec cfg workers timeout pid
	while [ "$i" -lt "$n" ] || [ "$running" -gt 0 ]; do
		while [ "$i" -lt "$n" ] && [ "$running" -lt "$max" ]; do
			job="${jobs[$i]}"
			i=$((i + 1))
			IFS='|' read -r label spec cfg workers timeout <<<"$job"
			tlc_run "$label" "$spec" "$cfg" "$TLC_TMP/out-$label" "$workers" "$timeout" &
			pids+=("$!")
			running=$((running + 1))
		done
		alive=()
		for pid in "${pids[@]}"; do
			if kill -0 "$pid" 2>/dev/null; then
				alive+=("$pid")
			else
				wait "$pid" 2>/dev/null || true
				running=$((running - 1))
			fi
		done
		pids=("${alive[@]}")
		if [ "$running" -gt 0 ]; then
			sleep 0.1
		fi
	done
	for job in "${jobs[@]}"; do
		label="${job%%|*}"
		tlc_result "$label"
		tlc_row "$label"
	done
	return 0
}

# tlc_pool <max-parallel> <job>...
tlc_pool() {
	local max="$1"
	shift
	tlc_run_jobs "$max" "$@"
	local job label failed=0
	for job in "$@"; do
		label="${job%%|*}"
		tlc_result "$label"
		if [ "$tlc_verdict" != "pass" ]; then
			failed=$((failed + 1))
			tlc_fail_detail "$label"
		fi
	done
	if [ "$failed" -gt 0 ]; then
		return 1
	fi
	return 0
}
