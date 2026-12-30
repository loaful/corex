#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
spec="$script_dir/EpicLifecycle.tla"

default_cfgs=(
	"$script_dir/EpicLifecycle.cfg"
	"$script_dir/EpicLifecycleMultiOpen.cfg"
	"$script_dir/EpicLifecycleHandBackSeq3.cfg"
	"$script_dir/EpicLifecycleChart.cfg"
	"$script_dir/EpicLifecycleSlots.cfg"
	"$script_dir/EpicLifecycleGrant.cfg"
	"$script_dir/EpicLifecycleDelivery.cfg"
	"$script_dir/EpicLifecycleDeliveryPlanB.cfg"
	"$script_dir/EpicLifecycleDeliveryRework.cfg"
)

if [ "$#" -gt 0 ]; then
	cfgs=("$@")
else
	cfgs=("${default_cfgs[@]}")
fi

resolve_java() {
	if [ -n "${JAVA_BIN:-}" ] && [ -x "$JAVA_BIN" ]; then
		printf '%s\n' "$JAVA_BIN"
		return 0
	fi
	if command -v java >/dev/null 2>&1 && java -version >/dev/null 2>&1; then
		command -v java
		return 0
	fi
	for cand in \
		"$HOME/.sdkman/candidates/java/current/bin/java" \
		"/opt/homebrew/opt/openjdk/bin/java" \
		"$HOME/.local/share/mise/installs/java/temurin-latest/bin/java"; do
		if [ -x "$cand" ] && "$cand" -version >/dev/null 2>&1; then
			printf '%s\n' "$cand"
			return 0
		fi
	done
	return 1
}

is_real_jar() {
	local p="$1"
	[ -f "$p" ] || return 1
	# Guard against mise shims symlinked to the mise executable instead of a JAR.
	if [ -L "$p" ]; then
		local target
		target="$(readlink "$p" 2>/dev/null || true)"
		case "$target" in
			*/mise|mise) return 1 ;;
		esac
	fi
	# ZIP/JAR files start with PK (0x50 0x4b).
	[ "$(LC_ALL=C head -c 2 "$p" 2>/dev/null || true)" = "PK" ]
}

resolve_tla2tools() {
	if [ -n "${TLA2TOOLS_JAR:-}" ] && is_real_jar "$TLA2TOOLS_JAR"; then
		printf '%s\n' "$TLA2TOOLS_JAR"
		return 0
	fi
	for cand in \
		"$HOME/.local/share/mise/installs/http-tla2tools/latest/tla2tools.jar" \
		"$HOME/.local/share/mise/shims/tla2tools.jar" \
		"/opt/homebrew/opt/tlaplus/libexec/tla2tools.jar"; do
		if is_real_jar "$cand"; then
			printf '%s\n' "$cand"
			return 0
		fi
	done
	return 1
}

java_bin="$(resolve_java)" || {
	printf 'error: no usable Java runtime found (set JAVA_BIN or install OpenJDK)\n' >&2
	exit 2
}

jar_path="$(resolve_tla2tools)" || {
	printf 'error: tla2tools.jar not found (set TLA2TOOLS_JAR or install TLA+ tools)\n' >&2
	exit 2
}

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

run_one() {
	local raw_cfg="$1"
	local cfg="$raw_cfg"
	if [ ! -f "$cfg" ] && [ -f "$script_dir/$cfg" ]; then
		cfg="$script_dir/$cfg"
	fi
	if [ ! -f "$cfg" ]; then
		printf 'error: TLC config not found: %s\n' "$cfg" >&2
		exit 2
	fi
	cfg="$(cd -P -- "$(dirname -- "$cfg")" && pwd -P)/$(basename -- "$cfg")"

	local cfg_base
	cfg_base="$(basename -- "$cfg" .cfg)"
	local run_dir="$tmpdir/run_${cfg_base}"
	local java_tmp="$run_dir/tmp"
	mkdir -p "$java_tmp"

	local out_file="$run_dir/tlc.out"
	cp "$spec" "$run_dir/EpicLifecycle.tla"
	cp "$cfg" "$run_dir/run.cfg"

	printf '=== TLC %s ===\n' "$cfg_base"

	# OffHeapDiskFPSet avoids an ArithmeticException in MSBDiskFPSet's fingerprint
	# collision estimate on JetBrains Runtime 21 x86_64 under Rosetta while keeping
	# full TLC safety and deadlock checking identical across all JVMs.
	# -Djava.io.tmpdir isolates each invocation's extracted TLA+ standard modules
	# so concurrent TLC runs never collide in /tmp.
	# -XX:MaxDirectMemorySize gives OffHeapDiskFPSet room for every config's
	# fingerprints (MultiOpen's ~12.6M need ~100MB; TLC otherwise gets 64MB
	# and flushes to disk). On one unchanged spec, 4-worker JBR 21 runs with
	# 64MB reported 12,683,882 and 12,733,460 distinct MultiOpen states;
	# runs with 2g, one with 1 worker, and one on Temurin 25 all report
	# 12,612,093.
	# A per-config wall-clock budget: a state-space explosion must fail fast
	# instead of running unbounded. COREX_TLC_TIMEOUT_SEC overrides it.
	local timeout_sec="${COREX_TLC_TIMEOUT_SEC:-180}"
	set +e
	(
		cd "$run_dir"
		exec "$java_bin" \
			-XX:+UseParallelGC \
			-XX:MaxDirectMemorySize=2g \
			-Djava.io.tmpdir="$java_tmp" \
			-Dtlc2.tool.fp.FPSet.impl=tlc2.tool.fp.OffHeapDiskFPSet \
			-cp "$jar_path" \
			tlc2.TLC \
			-workers "${TLC_WORKERS:-4}" \
			-metadir "$run_dir/meta" \
			-cleanup \
			-config "$run_dir/run.cfg" \
			"$run_dir/EpicLifecycle.tla"
	) >"$out_file" 2>&1 &
	local jpid=$!
	local waited=0
	while kill -0 "$jpid" 2>/dev/null && [ "$waited" -lt "$timeout_sec" ]; do
		sleep 1
		waited=$((waited + 1))
	done
	if kill -0 "$jpid" 2>/dev/null; then
		: >"$run_dir/timedout"
		kill -TERM "$jpid" 2>/dev/null
		sleep 3
		kill -KILL "$jpid" 2>/dev/null
	fi
	wait "$jpid"
	local rc=$?
	set -e

	cat "$out_file"

	if [ -f "$run_dir/timedout" ]; then
		printf 'error: TLC exceeded the %ss budget for %s (state-space explosion); bound the config\n' "$timeout_sec" "$cfg_base" >&2
		exit 1
	fi

	if [ "$rc" -ne 0 ]; then
		exit "$rc"
	fi

	if grep -Eq '^(Error:|Invariant .* is violated|Temporal properties were violated|Deadlock reached)' "$out_file"; then
		exit 1
	fi

	if ! grep -Fq 'Model checking completed. No error has been found.' "$out_file"; then
		printf 'error: TLC exited 0 without reporting clean completion for %s\n' "$cfg_base" >&2
		exit 1
	fi
	printf 'PASS: %s\n' "$cfg_base"
}

for cfg in "${cfgs[@]}"; do
	run_one "$cfg"
done
