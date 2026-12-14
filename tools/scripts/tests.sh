#!/usr/bin/env bash
# Run the repository test suites.
#
# Usage:
#   ./scripts/tests.sh                 # run local Go unit suites
#   ./scripts/tests.sh --external      # run live/external MCP tests only
#   ./scripts/tests.sh --unit          # run non-live Go tests only
#   ./scripts/tests.sh --external -run TestLiveSmokeTest
#   ./scripts/tests.sh --external --reset # restore snapshots before live tests
#
# Unknown flags are forwarded to "go test" for Go-based suites.

set -euo pipefail

GO_BIN="${GO:-$(command -v go 2>/dev/null || printf 'go')}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PROJECT_ROOT="$(cd "$ROOT/.." && pwd)"
CONFIG="${NTPILOT_LIVE_CONFIG:-$PROJECT_ROOT/config/live.yaml}"
SIMULATOR="${NTPILOT_SIMULATOR_PATH:-$ROOT/build/usbip-bulk.exe}"

RUN_UNIT=0
RUN_EXTERNAL=0
SELECTORS=0
GO_TEST_ARGS=()
HAS_RUN_FILTER=0
RESET_EXTERNAL=0

fail() { echo "FAIL: $*" >&2; exit 1; }

usage() {
  cat <<'EOF'
Usage: ./scripts/tests.sh [selectors] [go test flags]

Selectors:
  --unit          Run non-live Go tests only
  --external      Run live/external MCP tests only
  --reset         Restore configured VM snapshots before external tests
  --help          Show this help

If no selector is provided, the script runs the local unit suite.
Additional arguments are forwarded to Go test invocations.
EOF
}

while (($#)); do
  case "$1" in
    --unit)
      RUN_UNIT=1
      SELECTORS=1
      ;;
    --external)
      RUN_EXTERNAL=1
      SELECTORS=1
      ;;
    --reset)
      RESET_EXTERNAL=1
      ;;
    --help|-h)
      usage
      exit 0
      ;;
    --)
      shift
      GO_TEST_ARGS+=("$@")
      break
      ;;
    *)
      GO_TEST_ARGS+=("$1")
      ;;
  esac
  shift
done

if (( ! SELECTORS )); then
  RUN_UNIT=1
fi

if (( RESET_EXTERNAL && ! RUN_EXTERNAL )); then
  fail "--reset requires --external"
fi

for ((i = 0; i < ${#GO_TEST_ARGS[@]}; i++)); do
  case "${GO_TEST_ARGS[i]}" in
    -run|-test.run)
      HAS_RUN_FILTER=1
      ((i+=1))
      ;;
    -run=*|-test.run=*)
      HAS_RUN_FILTER=1
      ;;
  esac
done

# -- Environment checks -----------------------------------------------
if (( RUN_UNIT || RUN_EXTERNAL )); then
  command -v "$GO_BIN" &>/dev/null || fail "Go toolchain not found (tried $GO_BIN)"
  echo "==> Go version: $("$GO_BIN" version)"
fi

if (( RUN_EXTERNAL )); then
  [[ -f "$CONFIG" ]] || fail "Missing live config: $CONFIG
  Copy docs/configs/ntpilot-mcp-config-sample.yaml to config/live.yaml and fill it in,
  or set NTPILOT_LIVE_CONFIG to another path."
  echo "==> Live config: $CONFIG"
fi

cfg_value() {
  awk -v section="$1" -v key="$2" '
    $0 ~ "^" section ":" { inside=1; next }
    inside && $0 ~ /^[^[:space:]#]/ { exit }
    inside && $1 == key ":" { gsub(/^['\''\"]|['\''\"]$/, "", $2); print $2; exit }
  ' "$CONFIG"
}

run_external_hard_reset() {
  local bootstrap_test=TestLiveRestoreLab output
  echo "==> External reset: restoring clean VM snapshots before live tests …"
  export NTPILOT_LIVE_CONFIG="$CONFIG"
  export NTPILOT_SIMULATOR_PATH="$SIMULATOR"
  output="$(mktemp)"
  if ! (cd "$ROOT" && "$GO_BIN" test -p 1 -count=1 -timeout 20m -v ./internal/mcp -run "^${bootstrap_test}\$") | tee "$output"; then
    rm -f "$output"
    fail "Hard reset bootstrap failed; refusing to run external tests on a dirty lab state."
  fi
  # go test exits 0 when -run matches nothing, so a renamed test would turn
  # the bootstrap into a silent no-op. Require that it actually passed.
  if ! grep -q -- "--- PASS: ${bootstrap_test} " "$output"; then
    rm -f "$output"
    fail "Hard reset bootstrap test ${bootstrap_test} did not run; refusing to run external tests on an unrestored lab."
  fi
  rm -f "$output"
  echo
}

run_external_preflight() {
  echo "==> Preflight: checking external-test prerequisites …"

  if [[ ! -f "$SIMULATOR" ]]; then
    echo "    Simulator binary not found at $SIMULATOR; building …"
    (cd "$PROJECT_ROOT" && make busbip-sample) || fail "Could not build simulator (make busbip-sample)"
  fi
  [[ -f "$SIMULATOR" ]] || fail "Simulator binary still not found at $SIMULATOR after build"

  MANAGER_URL=$(cfg_value vm_manager url)
  MANAGER_USER=$(cfg_value vm_manager username)
  MANAGER_PASS=$(cfg_value vm_manager password)
  DEBUGGER_VM=$(cfg_value vm_manager debugger_vm)
  DEBUGGEE_VM=$(cfg_value vm_manager debuggee_vm)

  [[ -n "$MANAGER_URL" ]] || fail "Missing vm_manager.url in $CONFIG"
  [[ -n "$DEBUGGER_VM" ]] || fail "Missing vm_manager.debugger_vm in $CONFIG"
  [[ -n "$DEBUGGEE_VM" ]] || fail "Missing vm_manager.debuggee_vm in $CONFIG"

  DBG_URL="${MANAGER_URL%/}/api/vms/$DEBUGGER_VM/services/winexecutor"
  DEE_URL="${MANAGER_URL%/}/api/vms/$DEBUGGEE_VM/services/winexecutor"
  WDB_URL="${MANAGER_URL%/}/api/vms/$DEBUGGER_VM/services/windbgremote"

  url_hostport() {
    local url="$1"
    local rest="${url#*://}"
    rest="${rest%%/*}"
    echo "$rest"
  }

  check_tunnel() {
    local label="$1" addr="$2"
    local host="${addr%%:*}" port="${addr##*:}"
    if ! timeout 3 bash -c "echo >/dev/tcp/$host/$port" 2>/dev/null; then
      fail "$label tunnel is not reachable at $addr
  Ensure the host tunnels are running and reachable via host.docker.internal."
    fi
    echo "    ✓ $label ($addr)"
  }

  check_health() {
    local label="$1" url="$2" user="$3" pass="$4"
    local status
    status=$(curl -sk --connect-timeout 5 --max-time 10 -o /dev/null -w '%{http_code}' \
             -u "$user:$pass" "$url/health" 2>/dev/null) || true
    if [[ "$status" != "200" ]]; then
      fail "$label health check failed (HTTP $status at $url/health)"
    fi
    echo "    ✓ $label healthy"
  }

  echo "==> Preflight: checking vm-manager endpoint …"
  check_tunnel "vm-manager" "$(url_hostport "$MANAGER_URL")"

  echo "==> Preflight: checking service health …"
  check_health "Debugger WinExecutor (proxied)" "$DBG_URL" "$MANAGER_USER" "$MANAGER_PASS"
  check_health "WinDBGRemote (proxied)"         "$WDB_URL" "$MANAGER_USER" "$MANAGER_PASS"

  status_json=$(curl -sk --max-time 5 -u "$MANAGER_USER:$MANAGER_PASS" "$WDB_URL/target/status" 2>/dev/null) || true
  session_state=$(printf '%s' "$status_json" | grep -o '"session_state":"[^"]*"' | head -1 | cut -d'"' -f4) || true
  target_state=$(printf '%s' "$status_json" | grep -o '"target_state":"[^"]*"' | head -1 | cut -d'"' -f4) || true

  if [[ "$session_state" == "detached" || "$session_state" == "disconnected" || -z "$session_state" ]]; then
    echo "    ! WinDBGRemote is session=$session_state target=$target_state. Attaching debugger session …"
    curl -sk --max-time 30 -u "$MANAGER_USER:$MANAGER_PASS" -X POST \
         -H 'Content-Type: application/json' -d '{}' \
         "$WDB_URL/attach" >/dev/null 2>&1 || true
  elif [[ "$session_state" != "attached" || "$target_state" == "unknown" ]]; then
    echo "    ! WinDBGRemote is session=$session_state target=$target_state. Resetting debugger session …"
    curl -sk --max-time 30 -u "$MANAGER_USER:$MANAGER_PASS" -X POST \
         -H 'Content-Type: application/json' -d '{}' \
         "$WDB_URL/reset" >/dev/null 2>&1 || true
  fi

  status_json=$(curl -sk --max-time 5 -u "$MANAGER_USER:$MANAGER_PASS" "$WDB_URL/target/status" 2>/dev/null) || true
  session_state=$(printf '%s' "$status_json" | grep -o '"session_state":"[^"]*"' | head -1 | cut -d'"' -f4) || true
  target_state=$(printf '%s' "$status_json" | grep -o '"target_state":"[^"]*"' | head -1 | cut -d'"' -f4) || true

  wait_for_debuggee_health() {
    local deadline=$((SECONDS + 180))
    local resumed=0
    while (( SECONDS < deadline )); do
      status=$(curl -sk --connect-timeout 3 --max-time 5 -o /dev/null -w '%{http_code}' \
               -u "$MANAGER_USER:$MANAGER_PASS" "$DEE_URL/health" 2>/dev/null) || true
      if [[ "$status" == "200" ]]; then
        if (( resumed )); then
          echo "    ✓ Debuggee WinExecutor healthy (after resume)"
        else
          echo "    ✓ Debuggee WinExecutor healthy"
        fi
        return 0
      fi

      status_json=$(curl -sk --max-time 5 -u "$MANAGER_USER:$MANAGER_PASS" "$WDB_URL/target/status" 2>/dev/null) || true
      target_state=$(printf '%s' "$status_json" | grep -o '"target_state":"[^"]*"' | head -1 | cut -d'"' -f4) || true
      session_state=$(printf '%s' "$status_json" | grep -o '"session_state":"[^"]*"' | head -1 | cut -d'"' -f4) || true

      if [[ "$session_state" == "detached" || "$session_state" == "disconnected" || -z "$session_state" ]]; then
        echo "    ! WinDBGRemote is session=$session_state target=$target_state while waiting for debuggee; attaching …"
        curl -sk --max-time 30 -u "$MANAGER_USER:$MANAGER_PASS" -X POST \
             -H 'Content-Type: application/json' -d '{}' \
             "$WDB_URL/attach" >/dev/null 2>&1 || true
      elif [[ "$session_state" != "attached" || "$target_state" == "unknown" ]]; then
        echo "    ! WinDBGRemote is session=$session_state target=$target_state while waiting for debuggee; resetting …"
        curl -sk --max-time 30 -u "$MANAGER_USER:$MANAGER_PASS" -X POST \
             -H 'Content-Type: application/json' -d '{}' \
             "$WDB_URL/reset" >/dev/null 2>&1 || true
      elif [[ "$target_state" == "stopped" ]]; then
        echo "    ! Debuggee target is stopped (boot breakpoint / BSOD). Resuming …"
        curl -sk --max-time 15 -u "$MANAGER_USER:$MANAGER_PASS" -X POST \
             -H 'Content-Type: application/json' -d '{"timeout_ms":10000}' \
             "$WDB_URL/target/resume" >/dev/null 2>&1 || true
        resumed=1
      else
        echo "    ! Debuggee WinExecutor not healthy yet (HTTP $status); waiting for it to come online …"
      fi

      sleep 5
    done
    return 1
  }

  wait_for_debuggee_health || fail "Debuggee WinExecutor did not become healthy within the startup wait window."

  echo "==> Preflight: all checks passed."
  echo
}

if (( RUN_UNIT )); then
  echo "==> Running go vet …"
  (cd "$ROOT" && "$GO_BIN" vet ./...)

  echo "==> Running Go unit tests …"
  (cd "$ROOT" && env -u NTPILOT_LIVE_CONFIG \
    "$GO_BIN" test -count=1 -timeout 15m -skip 'TestLive' "${GO_TEST_ARGS[@]}" ./...)
fi

if (( RUN_EXTERNAL )); then
  if (( RESET_EXTERNAL )); then
    run_external_hard_reset
  fi
  run_external_preflight
  echo "==> Running external/live tests …"
  export NTPILOT_LIVE_CONFIG="$CONFIG"
  export NTPILOT_SIMULATOR_PATH="$SIMULATOR"

  # The live suite reboots and snapshot-restores VMs repeatedly, and the tool
  # suite adds four more VM lifecycle operations with a 10m budget each.
  # The bootstrap hard reset above keeps its own 20m.
  EXTERNAL_TEST_ARGS=(-p 1 -count=1 -timeout 45m -v)
  if (( ! HAS_RUN_FILTER )); then
    EXTERNAL_TEST_ARGS+=(-run 'TestLive')
  fi

  (cd "$ROOT" && "$GO_BIN" test "${EXTERNAL_TEST_ARGS[@]}" "${GO_TEST_ARGS[@]}" ./cmd/ntpilot-mcp ./internal/mcp)
fi

echo "==> All requested tests passed."
