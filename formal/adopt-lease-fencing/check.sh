#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

resolve_java() {
  if [[ -n "${JAVA_BIN:-}" && -x "${JAVA_BIN}" ]]; then
    printf '%s\n' "${JAVA_BIN}"
    return 0
  fi
  if command -v java >/dev/null 2>&1 && java -version >/dev/null 2>&1; then
    command -v java
    return 0
  fi
  for candidate in \
    "${HOME}/.sdkman/candidates/java/current/bin/java" \
    "/opt/homebrew/opt/openjdk/bin/java"; do
    if [[ -x "${candidate}" ]] && "${candidate}" -version >/dev/null 2>&1; then
      printf '%s\n' "${candidate}"
      return 0
    fi
  done
  echo "error: Java runtime not found (set JAVA_BIN or install openjdk)" >&2
  return 1
}

resolve_tla2tools() {
  if [[ -n "${TLA2TOOLS_JAR:-}" && -f "${TLA2TOOLS_JAR}" ]]; then
    printf '%s\n' "${TLA2TOOLS_JAR}"
    return 0
  fi
  for candidate in \
    "${HOME}/.local/share/mise/installs/http-tla2tools/latest/tla2tools.jar" \
    "${HOME}/.local/share/mise/shims/tla2tools.jar" \
    "/opt/homebrew/opt/tlaplus/libexec/tla2tools.jar"; do
    if [[ -f "${candidate}" ]]; then
      printf '%s\n' "${candidate}"
      return 0
    fi
  done
  echo "error: tla2tools.jar not found (set TLA2TOOLS_JAR or install TLA+ tools)" >&2
  return 1
}

JAVA_BIN="$(resolve_java)"
TLA2TOOLS_JAR="$(resolve_tla2tools)"

tmpdir="$(mktemp -d)"
trap 'rm -rf "${tmpdir}"' EXIT

specs=(
  "AdoptLease"
  "QuarantineFencing"
  "LeadSingleSeat"
)

if [[ $# -gt 0 ]]; then
  specs=("$@")
fi

overall=0

for spec in "${specs[@]}"; do
  tla="${script_dir}/${spec}.tla"
  cfg="${script_dir}/${spec}.cfg"
  if [[ ! -f "${tla}" || ! -f "${cfg}" ]]; then
    echo "error: missing spec or config for ${spec} (${tla}, ${cfg})" >&2
    overall=1
    continue
  fi
  echo "==> Checking ${spec} with TLC"
  spec_meta="${tmpdir}/${spec}"
  mkdir -p "${spec_meta}"
  out_file="${tmpdir}/${spec}.out"

  set +e
  # OffHeapDiskFPSet avoids TLC 2.19's MSBDiskFPSet ArithmeticException during
  # post-check fingerprint collision estimation. It gets 1 GiB of off-heap
  # memory: with the 64 MiB TLC otherwise reports, AdoptLease's ~15M
  # distinct-state count came out higher than MSBDiskFPSet's and varied
  # with the fingerprint seed; with 1 GiB it matched under every seed tried.
  "${JAVA_BIN}" -XX:+UseParallelGC -XX:MaxDirectMemorySize=1g \
    -Dtlc2.tool.fp.FPSet.impl=tlc2.tool.fp.OffHeapDiskFPSet \
    -cp "${TLA2TOOLS_JAR}" tlc2.TLC \
    -workers 1 \
    -metadir "${spec_meta}" \
    -cleanup \
    -config "${cfg}" \
    "${tla}" >"${out_file}" 2>&1
  rc=$?
  set -e

  cat "${out_file}"

  if [[ ${rc} -ne 0 ]] || grep -Eq '(^Error:|Invariant .* is violated|Deadlock reached|Temporal properties were violated)' "${out_file}"; then
    echo "FAIL: ${spec} (exit ${rc})" >&2
    overall=1
  else
    echo "PASS: ${spec}"
  fi
done

exit "${overall}"
