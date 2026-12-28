#!/usr/bin/env bash
# Model-checks formal/hub-bell: the as-built configurations must pass, and
# each negative control must violate the one property it names, proving that
# property can fail.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

resolve_java() {
  if [[ -n "${JAVA_BIN:-}" ]]; then
    "$JAVA_BIN" -version >/dev/null 2>&1 && { printf '%s\n' "$JAVA_BIN"; return 0; }
    echo "error: JAVA_BIN='$JAVA_BIN' failed java -version" >&2
    return 1
  fi
  if command -v java >/dev/null 2>&1 && java -version >/dev/null 2>&1; then
    command -v java
    return 0
  fi
  local candidate
  for candidate in "$HOME/.sdkman/candidates/java/current/bin/java" "/opt/homebrew/opt/openjdk/bin/java"; do
    if [[ -x "$candidate" ]] && "$candidate" -version >/dev/null 2>&1; then
      printf '%s\n' "$candidate"
      return 0
    fi
  done
  echo "error: no working Java runtime found (set JAVA_BIN or install OpenJDK)" >&2
  return 1
}

is_jar() { [[ -f "$1" ]] && [[ "$(head -c 2 "$1" 2>/dev/null || true)" == "PK" ]]; }

resolve_tla2tools() {
  if [[ -n "${TLA2TOOLS_JAR:-}" ]]; then
    is_jar "$TLA2TOOLS_JAR" && { printf '%s\n' "$TLA2TOOLS_JAR"; return 0; }
    echo "error: TLA2TOOLS_JAR='$TLA2TOOLS_JAR' is not a JAR archive" >&2
    return 1
  fi
  local candidate
  for candidate in \
    "$HOME/.local/share/mise/installs/http-tla2tools/latest/tla2tools.jar" \
    "$HOME/.local/share/mise/shims/tla2tools.jar" \
    "/opt/homebrew/opt/tlaplus/libexec/tla2tools.jar"; do
    if is_jar "$candidate"; then
      printf '%s\n' "$candidate"
      return 0
    fi
  done
  echo "error: tla2tools.jar not found (set TLA2TOOLS_JAR or install tla2tools)" >&2
  return 1
}

JAVA_CMD="$(resolve_java)"
TLC_JAR="$(resolve_tla2tools)"

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

# tlc <label> <cfg>: runs TLC, leaving its output in $tmpdir/<label>.out
# and its exit status in $tlc_rc.
tlc() {
  local label="$1" cfg="$2"
  echo "==> Checking ${label} (HubBell.tla / ${cfg})"
  set +e
  # OffHeapDiskFPSet avoids TLC 2.19's MSBDiskFPSet ArithmeticException in
  # reportSuccess's fingerprint-collision estimate, after the check is done.
  "$JAVA_CMD" -XX:+UseParallelGC \
    -Dtlc2.tool.fp.FPSet.impl=tlc2.tool.fp.OffHeapDiskFPSet \
    -cp "$TLC_JAR" tlc2.TLC \
    -workers auto \
    -metadir "$tmpdir/meta-${label}" \
    -cleanup \
    -config "$SCRIPT_DIR/$cfg" \
    "$SCRIPT_DIR/HubBell.tla" >"$tmpdir/${label}.out" 2>&1
  tlc_rc=$?
  set -e
}

failures=0

expect_pass() {
  local label="$1" cfg="$2" out="$tmpdir/$1.out"
  tlc "$label" "$cfg"
  passes=$((passes + 1))
  if [[ $tlc_rc -ne 0 ]] || ! grep -q 'Model checking completed. No error has been found.' "$out" ||
    grep -Eq '(^Error:|is violated|Temporal properties were violated|TLC threw an unexpected exception)' "$out"; then
    echo "FAIL: ${label} (exit=${tlc_rc})" >&2
    cat "$out" >&2
    failures=$((failures + 1))
    return
  fi
  grep -E '(states generated|Finished in)' "$out" || true
  echo "PASS: ${label}"
}

# expect_violation <label> <cfg> <property>: the control must break exactly
# that invariant or temporal property (and not fail for any other reason).
# TLC does not name a violated temporal property, so the configuration must
# list no other.
expect_violation() {
  local label="$1" cfg="$2" prop="$3" out="$tmpdir/$1.out" listed
  tlc "$label" "$cfg"
  controls=$((controls + 1))
  listed="$(sed -n '/^PROPERTIES/,$p' "$SCRIPT_DIR/$cfg" | sed '1d' | tr -d ' \n')"
  if grep -q "Invariant ${prop} is violated" "$out" ||
    { [[ "$listed" == "$prop" ]] && grep -q 'Temporal properties were violated' "$out"; }; then
    echo "PASS: ${label} violates ${prop} as designed"
    return
  fi
  echo "FAIL: ${label} was meant to violate ${prop} (exit=${tlc_rc})" >&2
  cat "$out" >&2
  failures=$((failures + 1))
}

passes=0
controls=0
expect_pass "hub-bell" "HubBell.cfg"
expect_pass "hub-bell-quiet" "HubBellQuiet.cfg"
expect_pass "hub-bell-two-entries" "HubBellTwoEntries.cfg"
expect_pass "hub-bell-project" "HubBellProject.cfg"
expect_violation "no-attempt-control" "HubBellNoAttempt.cfg" "NoSecondTargetWhileFirstLive"
expect_violation "no-notice-control" "HubBellNoNotice.cfg" "HeardOrShown"
expect_violation "last-spoken-control" "HubBellLastSpoken.cfg" "OnlyTheOwnerIsRung"
expect_violation "closed-silent-control" "HubBellClosedSilent.cfg" "HeardOrShown"
expect_violation "mark-failed-control" "HubBellMarkFailed.cfg" "RecordedMeansShown"
expect_violation "two-takers-control" "HubBellTwoTakers.cfg" "OneTakerGetsIt"
expect_violation "wrong-holder-control" "HubBellWrongHolder.cfg" "OnlyTheHolderIsRung"

if [[ $failures -ne 0 ]]; then
  echo "hub-bell formal check FAILED: ${failures} configuration(s) did not behave as designed." >&2
  exit 1
fi
echo "hub-bell formal check PASSED: ${passes} configurations verified, ${controls} negative controls fail as designed."
