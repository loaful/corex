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

# An argument is a module name (its <Module>.cfg) or the path of another .cfg
# for a module, such as an expected-failing replay (AdoptLeaseMovedFinish.cfg);
# a .cfg is checked against the module whose name begins its file name.
modules=("AdoptLease" "QuarantineFencing" "LeadSingleSeat")
run=0
for arg in "${specs[@]}"; do
  run=$((run + 1))
  if [[ "${arg}" == *.cfg ]]; then
    cfg="${arg}"
    [[ -f "${cfg}" ]] || cfg="${script_dir}/$(basename "${arg}")"
    cfg="$(cd "$(dirname "${cfg}")" 2>/dev/null && pwd)/$(basename "${cfg}")"
    spec=""
    for m in "${modules[@]}"; do
      if [[ "$(basename "${cfg}" .cfg)" == "${m}"* ]]; then
        spec="${m}"
      fi
    done
    if [[ -z "${spec}" ]]; then
      echo "error: no module for config ${arg}" >&2
      overall=1
      continue
    fi
  else
    spec="${arg}"
    cfg="${script_dir}/${spec}.cfg"
  fi
  tla="${script_dir}/${spec}.tla"
  if [[ ! -f "${tla}" || ! -f "${cfg}" ]]; then
    echo "error: missing spec or config for ${arg} (${tla}, ${cfg})" >&2
    overall=1
    continue
  fi
  echo "==> Checking ${spec} ($(basename "${cfg}")) with TLC"
  spec_meta="${tmpdir}/${run}-${spec}"
  mkdir -p "${spec_meta}"
  out_file="${tmpdir}/${run}-${spec}.out"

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
    echo "FAIL: ${spec} ($(basename "${cfg}"), exit ${rc})" >&2
    overall=1
  else
    echo "PASS: ${spec} ($(basename "${cfg}"))"
  fi
done

exit "${overall}"
