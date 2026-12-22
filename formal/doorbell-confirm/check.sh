#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"

resolve_java() {
	if [ -n "${JAVA_BIN:-}" ] && [ -x "${JAVA_BIN}" ] && "${JAVA_BIN}" -version >/dev/null 2>&1; then
		printf '%s\n' "${JAVA_BIN}"
		return 0
	fi
	if command -v java >/dev/null 2>&1 && java -version >/dev/null 2>&1; then
		command -v java
		return 0
	fi
	local cand
	for cand in \
		"$HOME/.sdkman/candidates/java/current/bin/java" \
		"/opt/homebrew/opt/openjdk/bin/java"; do
		if [ -x "$cand" ] && "$cand" -version >/dev/null 2>&1; then
			printf '%s\n' "$cand"
			return 0
		fi
	done
	printf 'error: Java runtime not found; set JAVA_BIN or install OpenJDK\n' >&2
	return 1
}

is_jar() {
	local path="$1"
	[ -r "$path" ] || return 1
	local magic
	magic="$(LC_ALL=C head -c 2 "$path" 2>/dev/null || true)"
	[ "$magic" = "PK" ]
}

resolve_tla2tools() {
	if [ -n "${TLA2TOOLS_JAR:-}" ] && is_jar "${TLA2TOOLS_JAR}"; then
		printf '%s\n' "${TLA2TOOLS_JAR}"
		return 0
	fi
	local cand
	for cand in \
		"$HOME/.local/share/mise/installs/http-tla2tools/latest/tla2tools.jar" \
		"$HOME/.local/share/mise/shims/tla2tools.jar" \
		"/opt/homebrew/opt/tlaplus/libexec/tla2tools.jar"; do
		if is_jar "$cand"; then
			printf '%s\n' "$cand"
			return 0
		fi
	done
	printf 'error: tla2tools.jar not found; set TLA2TOOLS_JAR or install tla2tools\n' >&2
	return 1
}

JAVA_BIN="$(resolve_java)"
TLA2TOOLS_JAR="$(resolve_tla2tools)"

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

run_tlc() {
	local cfg="$1"
	local label="$2"
	local work="$tmpdir/work-${label}"
	local out_file="$tmpdir/${label}.out"
	local status=0

	mkdir -p "$work"
	cp "$script_dir/DoorbellConfirm.tla" "$work/DoorbellConfirm.tla"
	cp "$cfg" "$work/run.cfg"

	set +e
	"$JAVA_BIN" -XX:+UseParallelGC \
		-Dtlc2.tool.fp.FPSet.impl=tlc2.tool.fp.OffHeapDiskFPSet \
		-cp "$TLA2TOOLS_JAR" tlc2.TLC \
		-workers 1 \
		-metadir "$tmpdir/meta-${label}" \
		-cleanup \
		-config "$work/run.cfg" \
		"$work/DoorbellConfirm.tla" >"$out_file" 2>&1
	status=$?
	set -e

	cat "$out_file"

	if [ "$status" -ne 0 ]; then
		printf 'error: TLC exited %d for %s\n' "$status" "$cfg" >&2
		return "$status"
	fi
	if grep -Eq '^(Error:|Invariant .* is violated|Temporal properties were violated|Deadlock reached)' "$out_file"; then
		printf 'error: TLC reported a violation or error for %s\n' "$cfg" >&2
		return 1
	fi
	if ! grep -q 'Model checking completed. No error has been found.' "$out_file"; then
		printf 'error: TLC did not report clean completion for %s\n' "$cfg" >&2
		return 1
	fi
}

case "${1:-}" in
	--unfenced-erase)
		run_tlc "$script_dir/DoorbellConfirmUnfencedErase.cfg" "unfenced-erase"
		;;
	--unfenced-write)
		run_tlc "$script_dir/DoorbellConfirmUnfencedWrite.cfg" "unfenced-write"
		;;
	""|--scoped)
		run_tlc "$script_dir/DoorbellConfirm.cfg" "in-adapter"
		run_tlc "$script_dir/DoorbellConfirmCodex.cfg" "codex"
		run_tlc "$script_dir/DoorbellConfirmStealth.cfg" "stealth"
		run_tlc "$script_dir/DoorbellConfirmChart.cfg" "chart"
		run_tlc "$script_dir/DoorbellConfirmTooWide.cfg" "too-wide"
		;;
	*)
		run_tlc "$1" "custom"
		;;
esac
