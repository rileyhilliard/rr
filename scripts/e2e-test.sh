#!/usr/bin/env bash
# shellcheck disable=SC2064  # We intentionally expand trap variables at definition time
#
# End-to-end CLI test script for rr
# Tests all CLI commands and flags against real hosts
#
# Usage:
#   ./scripts/e2e-test.sh          # Build and run all tests
#   ./scripts/e2e-test.sh --quick  # Skip slow tests (sync, remote execution)
#   ./scripts/e2e-test.sh --help   # Show help
#

# Note: We intentionally don't use 'set -e' because test functions return 1 on
# failure, and we want to continue running all tests to get a complete summary.
set -uo pipefail

# Colors
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[0;33m'
BLUE='\033[0;34m'
NC='\033[0m' # No Color

# Test counters
PASSED=0
FAILED=0
SKIPPED=0

# Options
QUICK_MODE=false
VERBOSE=false

# Binary path
RR_BIN=""

usage() {
    echo "Usage: $0 [OPTIONS]"
    echo ""
    echo "Options:"
    echo "  --quick    Skip slow tests (sync, remote execution)"
    echo "  --verbose  Show command output"
    echo "  --help     Show this help"
    echo ""
    echo "This script tests all rr CLI commands and flags."
}

log_info() {
    echo -e "${BLUE}[INFO]${NC} $1"
}

log_pass() {
    echo -e "${GREEN}[PASS]${NC} $1"
    PASSED=$((PASSED + 1))
}

log_fail() {
    echo -e "${RED}[FAIL]${NC} $1"
    FAILED=$((FAILED + 1))
}

log_skip() {
    echo -e "${YELLOW}[SKIP]${NC} $1"
    SKIPPED=$((SKIPPED + 1))
}

# Run a test command and check exit code
run_test() {
    local name="$1"
    local expected_exit="${2:-0}"
    shift 2
    local cmd=("$@")

    if $VERBOSE; then
        echo -e "${BLUE}[TEST]${NC} $name"
        echo "  Command: ${cmd[*]}"
    fi

    local output
    local exit_code=0
    output=$("${cmd[@]}" 2>&1) || exit_code=$?

    if [[ "$exit_code" -eq "$expected_exit" ]]; then
        log_pass "$name"
        if $VERBOSE && [[ -n "$output" ]]; then
            echo "$output" | head -5 | sed 's/^/  /'
        fi
        return 0
    else
        log_fail "$name (expected exit $expected_exit, got $exit_code)"
        if [[ -n "$output" ]]; then
            echo "$output" | head -10 | sed 's/^/  /'
        fi
        return 1
    fi
}

# Run a test and check output contains expected string
# Also verifies the command exits with expected code (default 0)
run_test_contains() {
    local name="$1"
    local expected="$2"
    local expected_exit="${3:-0}"
    shift 3
    local cmd=("$@")

    local output
    local exit_code=0
    output=$("${cmd[@]}" 2>&1) || exit_code=$?

    # Check both exit code and output content
    if [[ "$exit_code" -ne "$expected_exit" ]]; then
        log_fail "$name (expected exit $expected_exit, got $exit_code)"
        echo "$output" | head -5 | sed 's/^/  /'
        return 1
    fi

    # Use grep -F for fixed string matching and -- to prevent pattern as option
    if grep -qF -- "$expected" <<< "$output"; then
        log_pass "$name"
        return 0
    else
        log_fail "$name (output doesn't contain '$expected')"
        echo "$output" | head -5 | sed 's/^/  /'
        return 1
    fi
}

# Build the binary
build_binary() {
    log_info "Building rr binary..."
    RR_BIN="$(mktemp -d)/rr"
    # The tag turns off the login limit, which this many commands would reach.
    if go build -tags=rr_integration -o "$RR_BIN" ./cmd/rr; then
        log_pass "Build successful"
    else
        log_fail "Build failed"
        exit 1
    fi
}

# Test basic commands
test_basic_commands() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Basic Commands"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    run_test "version" 0 "$RR_BIN" version
    run_test "help" 0 "$RR_BIN" --help
    run_test "help (short)" 0 "$RR_BIN" -h
    run_test_contains "version output" "rr" 0 "$RR_BIN" version
}

# Test global flags
test_global_flags() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Global Flags"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    run_test "--quiet flag" 0 "$RR_BIN" --quiet tasks
    run_test "-q flag (short)" 0 "$RR_BIN" -q tasks
    run_test "--no-color flag" 0 "$RR_BIN" --no-color tasks
    run_test "--verbose flag" 0 "$RR_BIN" --verbose tasks
    run_test "-v flag rejected (removed shorthand)" 1 "$RR_BIN" -v tasks
    run_test "--machine flag" 0 "$RR_BIN" --machine tasks
    run_test "-m flag (short)" 0 "$RR_BIN" -m tasks
}

# Test tasks command
test_tasks_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Tasks Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    run_test "tasks" 0 "$RR_BIN" tasks
    run_test_contains "tasks lists test" "test" 0 "$RR_BIN" tasks
    run_test_contains "tasks lists build" "build" 0 "$RR_BIN" tasks
    run_test "tasks --machine" 0 "$RR_BIN" tasks --machine
}

# Test doctor command
test_doctor_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Doctor Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    run_test "doctor" 0 "$RR_BIN" doctor
    run_test "doctor --machine" 0 "$RR_BIN" doctor --machine
    run_test_contains "doctor shows CONFIG" "CONFIG" 0 "$RR_BIN" doctor
    run_test_contains "doctor shows SSH" "SSH" 0 "$RR_BIN" doctor
    run_test_contains "doctor shows HOSTS" "HOSTS" 0 "$RR_BIN" doctor
}

# Test status command
test_status_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Status Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    run_test "status" 0 "$RR_BIN" status
    run_test "status --machine" 0 "$RR_BIN" status --machine
    run_test_contains "status shows hosts" '"hosts"' 0 "$RR_BIN" status --machine
}

# Test host command
test_host_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Host Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    run_test "host list" 0 "$RR_BIN" host list
    run_test "host list --machine" 0 "$RR_BIN" host list --machine
    run_test_contains "host list shows config path" '"config":' 0 "$RR_BIN" host list --machine
}

# Test logs command
test_logs_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Logs Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    run_test "logs list" 0 "$RR_BIN" logs list
    run_test "logs list --machine" 0 "$RR_BIN" logs list --machine
}

# Test completion command
test_completion_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Completion Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    run_test "completion bash" 0 "$RR_BIN" completion bash
    run_test "completion zsh" 0 "$RR_BIN" completion zsh
    run_test "completion fish" 0 "$RR_BIN" completion fish
    run_test "completion powershell" 0 "$RR_BIN" completion powershell
}

# Test init command
test_init_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Init Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN

    # Test --help
    run_test_contains "init --help" "Creates a .rr.yaml" 0 "$RR_BIN" init --help

    # Test init in empty directory with --non-interactive (succeeds, creates config without hosts)
    run_test "init non-interactive without host" 0 \
        env -C "$test_dir" RR_NON_INTERACTIVE=true "$RR_BIN" init --skip-probe

    # Test init with existing config and no --force (should fail)
    echo "version: 1" > "$test_dir/.rr.yaml"
    run_test "init existing config no force (should fail)" 1 \
        env -C "$test_dir" "$RR_BIN" init --non-interactive --host testhost --skip-probe

    # Test init with --force overwrites existing config
    run_test "init with --force overwrites" 0 \
        env -C "$test_dir" HOME="$test_dir" "$RR_BIN" init --non-interactive --host testhost --skip-probe --force
}

# Test host add command (non-interactive)
test_host_add_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Host Add Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN
    mkdir -p "$test_dir/.rr"

    # Test host add --help
    run_test_contains "host add --help" "skip-probe" 0 "$RR_BIN" host add --help

    # Test non-interactive host add with all flags
    # shellcheck disable=SC2088  # Tilde is intentionally literal for remote expansion
    run_test "host add non-interactive" 0 \
        env HOME="$test_dir" "$RR_BIN" host add --name testhost --ssh "user@testserver" --dir "~/projects" --skip-probe

    # Test host add with duplicate name (should fail)
    run_test "host add duplicate (should fail)" 1 \
        env HOME="$test_dir" "$RR_BIN" host add --name testhost --ssh "user@other" --skip-probe

    # Verify host was added to config
    run_test_contains "host add verify in list" "testhost" 0 \
        env HOME="$test_dir" "$RR_BIN" host list

    # Test host add with tags and env
    run_test "host add with tags and env" 0 \
        env HOME="$test_dir" "$RR_BIN" host add --name taggedhost --ssh "tagged@server" --tag gpu --tag fast --env "CUDA_VISIBLE_DEVICES=0" --skip-probe
}

# Test unlock command
test_unlock_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Unlock Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    # Test unlock --help
    run_test_contains "unlock --help" "--all" 0 "$RR_BIN" unlock --help

    # Test unlock with invalid host (should fail)
    run_test "unlock invalid host (should fail)" 1 "$RR_BIN" unlock nonexistenthost
}

# Test logs clean command
test_logs_clean_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Logs Clean Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN
    mkdir -p "$test_dir/.rr/logs"

    # Test logs clean --help
    run_test_contains "logs clean --help" "--older" 0 "$RR_BIN" logs clean --help
    run_test_contains "logs clean --help shows --all" "--all" 0 "$RR_BIN" logs clean --help

    # Test logs clean with no logs (should succeed with no-op)
    run_test "logs clean empty" 0 env HOME="$test_dir" "$RR_BIN" logs clean

    # Test logs clean --all on empty
    run_test "logs clean --all empty" 0 env HOME="$test_dir" "$RR_BIN" logs clean --all

    # Test logs clean --older with valid duration
    run_test "logs clean --older 7d" 0 env HOME="$test_dir" "$RR_BIN" logs clean --older 7d

    # Test logs clean --older with invalid duration (should fail)
    run_test "logs clean --older invalid (should fail)" 1 "$RR_BIN" logs clean --older "badvalue"
}

# Test setup command (project setup; the SSH form needs a real host)
test_setup_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Setup Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN
    mkdir -p "$test_dir/proj/.git"
    echo "module example.com/x" > "$test_dir/proj/go.mod"

    # Test setup --help
    run_test_contains "setup --help" "SSH" 0 "$RR_BIN" setup --help

    # With no host, setup writes .rr.yaml for the detected stack and lists next steps
    run_test_contains "setup no args reports next steps" "next_steps" 0 \
        env -C "$test_dir/proj" HOME="$test_dir" "$RR_BIN" setup
    run_test_contains "setup no args wrote go tasks" "go test ./..." 0 \
        cat "$test_dir/proj/.rr.yaml"
}

# Test JSON output modes
test_json_output() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing JSON Output Modes"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    # Test tasks --json
    run_test_contains "tasks --json" "\"tasks\"" 0 "$RR_BIN" tasks --json

    # Test host list --json (use temp home with hosts)
    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN
    mkdir -p "$test_dir/.rr"

    # Add a host first
    env HOME="$test_dir" "$RR_BIN" host add --name jsontest --ssh "test@server" --skip-probe >/dev/null 2>&1

    run_test_contains "host list --json" "\"hosts\"" 0 \
        env HOME="$test_dir" "$RR_BIN" host list --json

    run_test_contains "host list --json has name" "jsontest" 0 \
        env HOME="$test_dir" "$RR_BIN" host list --json
}

# Test --config flag
test_config_flag() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing --config Flag"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN

    # Create a custom config as .rr.yaml in test dir (tasks command looks for .rr.yaml in cwd)
    cat > "$test_dir/.rr.yaml" << 'EOF'
version: 1
local_fallback: true
tasks:
  custom-task:
    description: Custom task from custom config
    run: echo custom-output
EOF

    # Test tasks lists custom task when in directory with .rr.yaml
    run_test_contains "config: custom config tasks" "custom-task" 0 \
        env -C "$test_dir" "$RR_BIN" tasks

    # Test --config with invalid path from empty dir (should fail)
    local empty_dir
    empty_dir=$(mktemp -d)
    run_test "config: invalid path (should fail)" 1 \
        env -C "$empty_dir" "$RR_BIN" --config "/nonexistent/path.yaml" tasks
    rm -rf "$empty_dir"

    # A bad explicit --config must fail even when the cwd has a valid
    # .rr.yaml - silently falling back to it hides the typo.
    run_test "config: invalid path ignores local .rr.yaml (should fail)" 1 \
        env -C "$test_dir" "$RR_BIN" --config "/nonexistent/path.yaml" tasks
}

# Test --local flag with tasks
test_local_flag() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing --local Flag"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN

    cat > "$test_dir/.rr.yaml" << 'EOF'
version: 1
local_fallback: false
tasks:
  local-test:
    run: echo local-test-output
EOF

    # Test --local forces local execution even when local_fallback is false
    run_test_contains "local: --local flag works" "local-test-output" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" local-test --local
}

# Test sync command
test_sync_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Sync Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    if $QUICK_MODE; then
        log_skip "sync (quick mode)"
        log_skip "sync --dry-run (quick mode)"
        return
    fi

    run_test "sync --dry-run" 0 "$RR_BIN" sync --dry-run
    run_test "sync" 0 "$RR_BIN" sync
}

# Test exec command
test_exec_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Exec Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    if $QUICK_MODE; then
        log_skip "exec (quick mode)"
        return
    fi

    run_test "exec echo test" 0 "$RR_BIN" exec "echo test"
    run_test_contains "exec output" "test" 0 "$RR_BIN" exec "echo test"
    run_test "exec --quiet" 0 "$RR_BIN" exec --quiet "echo test"
}

# Test run command
test_run_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Run Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    if $QUICK_MODE; then
        log_skip "run (quick mode)"
        return
    fi

    run_test "run echo test" 0 "$RR_BIN" run "echo test"
    run_test "run --local" 0 "$RR_BIN" run --local "echo test"
    run_test "run --quiet" 0 "$RR_BIN" run --quiet "echo test"
}

# Test task execution
test_task_execution() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Task Execution"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    if $QUICK_MODE; then
        log_skip "task: test (quick mode)"
        log_skip "task: lint (quick mode)"
        log_skip "task: vet (quick mode)"
        return
    fi

    run_test "task: vet" 0 "$RR_BIN" vet
    run_test "task: lint" 0 "$RR_BIN" lint
    run_test "task: test" 0 "$RR_BIN" test
}

# Test parallel execution
test_parallel_execution() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Parallel Execution"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    if $QUICK_MODE; then
        log_skip "parallel: quick-check (quick mode)"
        return
    fi

    run_test "parallel: quick-check" 0 "$RR_BIN" quick-check
}

# Test parallel task flags
test_parallel_flags() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Parallel Task Flags"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    # Create temp config with parallel task
    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN

    cat > "$test_dir/.rr.yaml" << 'EOF'
version: 1
local_fallback: true
tasks:
  task1:
    run: echo task1-done
  task2:
    run: echo task2-done
  parallel-test:
    description: Test parallel execution
    parallel:
      - task1
      - task2
    fail_fast: false
EOF

    # Test --dry-run flag (works without execution)
    run_test_contains "parallel: --dry-run" "Dry run" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" parallel-test --dry-run

    # Test --dry-run shows tasks
    run_test_contains "parallel: --dry-run shows tasks" "task1" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" parallel-test --dry-run

    if $QUICK_MODE; then
        log_skip "parallel: --local (quick mode)"
        log_skip "parallel: --fail-fast (quick mode)"
        log_skip "parallel: --max-parallel (quick mode)"
        log_skip "parallel: --no-logs (quick mode)"
        log_skip "parallel: --stream (quick mode)"
        return
    fi

    # Test --local flag with parallel tasks (check summary shows success)
    run_test_contains "parallel: --local" "passed" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" parallel-test --local

    # Test --fail-fast flag
    run_test "parallel: --fail-fast" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" parallel-test --local --fail-fast

    # Test --max-parallel flag
    run_test "parallel: --max-parallel 1" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" parallel-test --local --max-parallel 1

    # Test --no-logs flag
    run_test "parallel: --no-logs" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" parallel-test --local --no-logs

    # Test --stream flag (check for task output in stream mode)
    run_test_contains "parallel: --stream" "task1-done" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" parallel-test --local --stream
}

# Test ps command
test_ps_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Ps Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    run_test_contains "ps lists each host's status" '"status":' 0 "$RR_BIN" ps
    run_test "ps --pretty" 0 "$RR_BIN" ps --pretty
    run_test "ps with an unknown host (should fail)" 1 "$RR_BIN" ps --host nonexistenthost
}

# Test sharded tasks
test_sharded_task() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Sharded Tasks"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN

    cat > "$test_dir/.rr.yaml" << 'EOF'
version: 1
tasks:
  suite:
    run: echo part {shard} of {shards} {args}
    shards: 3
EOF

    run_test_contains "shards: --dry-run shows every shard" "part 3 of 3" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" suite --dry-run
    run_test_contains "shards: --shards sets the count" "part 5 of 5" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" suite --shards 5 --dry-run
    run_test_contains "shards: --local runs the suite whole" "part 1 of 1" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" suite --local
}

# Give rr hook the payload a coding agent sends before a shell command
hook_with() {
    local dir="$1" command="$2"
    printf '{"tool_name":"Bash","tool_input":{"command":"%s"},"cwd":"%s"}' "$command" "$dir" |
        env -u CI -u RR_LOCAL "$RR_BIN" hook
}

# Test the coding agent hook
test_hook_command() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Hook Command"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN

    cat > "$test_dir/.rr.yaml" << 'EOF'
version: 1
tasks:
  suite:
    run: npx vitest run {args}
    replaces: [vitest run]
EOF
    touch "$test_dir/a.test.ts"

    run_test_contains "hook: refuses a replaced command and names the task" "rr suite a.test.ts" 2 \
        hook_with "$test_dir" "npx vitest run a.test.ts"
    run_test "hook: lets RR_LOCAL=1 through" 0 \
        hook_with "$test_dir" "RR_LOCAL=1 npx vitest run a.test.ts"
    run_test "hook: lets other commands through" 0 \
        hook_with "$test_dir" "ls -la"
}

# Test task dependencies
test_task_dependencies() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Task Dependencies"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    # Create a temp directory for dependency test config
    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN

    # Create test config with dependent tasks
    cat > "$test_dir/.rr.yaml" << 'EOF'
version: 1
local_fallback: true
tasks:
  step1:
    run: echo step1-output
  step2:
    depends:
      - step1
    run: echo step2-output
  pipeline:
    depends:
      - step1
      - step2
    description: Run the full pipeline
EOF

    # Test --local flag with dependencies (should work without remote hosts)
    run_test_contains "deps: linear chain" "step1-output" 0 "$RR_BIN" --config "$test_dir/.rr.yaml" step2 --local
    run_test_contains "deps: pipeline" "step2-output" 0 "$RR_BIN" --config "$test_dir/.rr.yaml" pipeline --local

    # Test --skip-deps flag
    run_test_contains "deps: --skip-deps" "step2-output" 0 "$RR_BIN" --config "$test_dir/.rr.yaml" step2 --local --skip-deps

    # Verify --skip-deps actually skips dependencies (step1 output should NOT appear)
    local output
    output=$("$RR_BIN" --config "$test_dir/.rr.yaml" step2 --local --skip-deps 2>&1)
    if [[ "$output" == *"step1-output"* ]]; then
        log_fail "deps: --skip-deps should not run step1"
    else
        log_pass "deps: --skip-deps correctly skips dependencies"
    fi

    # Test help shows dependency info
    run_test_contains "deps: help shows dependencies" "Dependencies:" 0 "$RR_BIN" --config "$test_dir/.rr.yaml" step2 --help
    run_test_contains "deps: help shows --skip-deps flag" "--skip-deps" 0 "$RR_BIN" --config "$test_dir/.rr.yaml" step2 --help

    # Test parallel dependencies
    cat > "$test_dir/.rr.yaml" << 'EOF'
version: 1
local_fallback: true
tasks:
  lint:
    run: echo lint-output
  typecheck:
    run: echo typecheck-output
  test:
    run: echo test-output
  ci:
    depends:
      - parallel: [lint, typecheck]
      - test
    description: Run CI pipeline
EOF

    run_test_contains "deps: parallel group" "lint-output" 0 "$RR_BIN" --config "$test_dir/.rr.yaml" ci --local
    run_test_contains "deps: parallel group (typecheck)" "typecheck-output" 0 "$RR_BIN" --config "$test_dir/.rr.yaml" ci --local
    run_test_contains "deps: parallel group (test)" "test-output" 0 "$RR_BIN" --config "$test_dir/.rr.yaml" ci --local
}

# Test --from flag for dependencies
test_from_flag() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing --from Flag for Dependencies"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN

    cat > "$test_dir/.rr.yaml" << 'EOF'
version: 1
local_fallback: true
tasks:
  step1:
    run: echo step1-output
  step2:
    depends:
      - step1
    run: echo step2-output
  step3:
    depends:
      - step2
    run: echo step3-output
EOF

    # Test --from flag starts from specified task
    local output
    output=$("$RR_BIN" --config "$test_dir/.rr.yaml" step3 --local --from step2 2>&1)

    # Should NOT contain step1-output (skipped)
    if [[ "$output" == *"step1-output"* ]]; then
        log_fail "from: --from step2 should skip step1"
    else
        log_pass "from: --from step2 skips step1"
    fi

    # Should contain step2-output
    if [[ "$output" == *"step2-output"* ]]; then
        log_pass "from: --from step2 runs step2"
    else
        log_fail "from: --from step2 should run step2"
    fi

    # Test --from help is shown
    run_test_contains "from: help shows --from flag" "--from" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" step3 --help
}

# Test multi-step tasks
test_multi_step_tasks() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Multi-Step Tasks"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN

    cat > "$test_dir/.rr.yaml" << 'EOF'
version: 1
local_fallback: true
tasks:
  multi-step:
    description: Multi-step task
    steps:
      - name: Step 1
        run: echo step-one
      - name: Step 2
        run: echo step-two
      - name: Step 3
        run: echo step-three
EOF

    # Test multi-step task execution
    local output
    output=$("$RR_BIN" --config "$test_dir/.rr.yaml" multi-step --local 2>&1)

    if [[ "$output" == *"step-one"* ]] && [[ "$output" == *"step-two"* ]] && [[ "$output" == *"step-three"* ]]; then
        log_pass "multi-step: all steps execute"
    else
        log_fail "multi-step: all steps should execute"
        echo "$output" | head -10 | sed 's/^/  /'
    fi

    # Test help shows steps
    run_test_contains "multi-step: help shows description" "Multi-step task" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" multi-step --help
}

# Test task argument passing
test_task_arguments() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Task Argument Passing"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    local test_dir
    test_dir=$(mktemp -d)
    trap "rm -rf '$test_dir'" RETURN

    cat > "$test_dir/.rr.yaml" << 'EOF'
version: 1
local_fallback: true
tasks:
  echo-args:
    description: Echo arguments
    run: echo
EOF

    # Test passing arguments to tasks
    run_test_contains "args: pass extra args" "extra-arg" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" echo-args --local "extra-arg"

    run_test_contains "args: pass multiple args" "arg2" 0 \
        "$RR_BIN" --config "$test_dir/.rr.yaml" echo-args --local "arg1" "arg2"
}

# Test error cases
test_error_cases() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Error Cases"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    run_test "run with no args (should fail)" 1 "$RR_BIN" run
    run_test "exec with no args (should fail)" 1 "$RR_BIN" exec
    run_test "unknown command (should fail)" 1 "$RR_BIN" unknowncommand
    run_test "invalid task (should fail)" 1 "$RR_BIN" nonexistenttask
}

# --- Local host (no SSH needed) ---------------------------------------------
# Everything here runs against a throwaway HOME. HOME/USERPROFILE are set only
# on each rr invocation (see lh), never exported, so the other sections, the
# real ~/.rr and /tmp/rr-locks are never touched. The project's lock.dir lives
# under the temp dir too.
LH_ROOT=""
LH_HOME=""
LH_PIDS=""

# Run rr from DIR against the temp HOME: lh DIR rr-args...
lh() {
    local dir="$1"
    shift
    (cd "$dir" && HOME="$LH_HOME" USERPROFILE="$LH_HOME" exec "$RR_BIN" "$@")
}

# Stop background jobs and remove the temp dir. Safe to call twice.
local_host_cleanup() {
    local pid
    for pid in $LH_PIDS; do
        kill "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    done
    LH_PIDS=""
    if [[ -n "$LH_ROOT" ]]; then
        rm -rf "$LH_ROOT"
        LH_ROOT=""
    fi
}

# Wait until FILE contains PATTERN (grep -F), up to ~10s.
lh_wait_for() {
    local file="$1" pattern="$2" i
    for ((i = 0; i < 100; i++)); do
        grep -qF -- "$pattern" "$file" 2>/dev/null && return 0
        sleep 0.1
    done
    return 1
}

# Assert FILE contains PATTERN (grep -F)
lh_assert_contains() {
    local name="$1" file="$2" pattern="$3"
    if grep -qF -- "$pattern" "$file"; then
        log_pass "$name"
    else
        log_fail "$name (missing '$pattern')"
        head -c 600 "$file" | sed 's/^/  /'
    fi
}

# Assert FILE has a line matching the extended regex PATTERN
lh_assert_line() {
    local name="$1" file="$2" pattern="$3"
    if grep -qE -- "$pattern" "$file"; then
        log_pass "$name"
    else
        log_fail "$name (no line matching '$pattern')"
        head -c 600 "$file" | sed 's/^/  /'
    fi
}

test_local_host() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Local Host (no SSH)"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    LH_ROOT=$(mktemp -d)
    LH_HOME="$LH_ROOT/home"
    mkdir -p "$LH_HOME" "$LH_ROOT/proj/sub"
    test_local_host_body "$LH_ROOT/proj"
    local_host_cleanup
}

test_local_host_body() {
    local proj="$1"
    local out="$LH_ROOT/out" err="$LH_ROOT/err"

    cat > "$proj/.rr.yaml" << EOF
version: 1
lock:
  dir: $LH_ROOT/locks
  timeout: 1m
tasks:
  where:
    run: pwd
EOF

    # 1. Add the host
    run_test "local host: host add --local" 0 \
        lh "$proj" host add --local --name dev --tag fast
    lh "$proj" host list > "$out" 2>&1
    lh_assert_contains "local host: host list shows local" "$out" '"local": true'

    # host add can't set setup_commands, so write the config the way a user would
    cat > "$LH_HOME/.rr/config.yaml" << 'EOF'
version: 1
hosts:
  dev:
    local: true
    tags: [fast]
    setup_commands:
      - export FROM_SETUP=setup-value
EOF

    # 2. rr run keeps the invocation dir, applies setup_commands, skips sync
    # shellcheck disable=SC2016  # $FROM_SETUP must expand in the host's shell, not here
    lh "$proj/sub" run 'pwd; echo "setup=$FROM_SETUP"' > "$out" 2> "$err"
    lh_assert_line "local host: run keeps the subdir" "$out" '/proj/sub$'
    lh_assert_contains "local host: setup_commands applied" "$out" "setup=setup-value"
    lh_assert_contains "local host: sync skipped in_place" "$err" \
        '"phase":"sync","status":"skipped","details":{"reason":"in_place"}'

    # 3. Tasks run at the project root
    lh "$proj/sub" where > "$out" 2> "$err"
    lh_assert_line "local host: task runs at project root" "$out" '/proj$'

    # 4. Concurrent runs queue on the lock instead of overlapping
    local marker="$LH_ROOT/marker" i pid pids="" failed_runs=0
    : > "$marker"
    for i in 1 2 3; do
        lh "$proj" run "echo start >> '$marker'; sleep 2; echo X; echo end >> '$marker'" \
            > "$LH_ROOT/c$i.out" 2> "$LH_ROOT/c$i.err" &
        pids="$pids $!"
    done
    LH_PIDS="$LH_PIDS$pids"
    for pid in $pids; do
        wait "$pid" || failed_runs=$((failed_runs + 1))
    done
    if [[ "$failed_runs" -eq 0 ]]; then
        log_pass "local host: 3 concurrent runs all succeed"
    else
        log_fail "local host: $failed_runs of 3 concurrent runs failed"
    fi
    if [[ "$(paste -sd, "$marker")" == "start,end,start,end,start,end" ]]; then
        log_pass "local host: concurrent runs don't overlap"
    else
        log_fail "local host: concurrent runs overlapped ($(paste -sd, "$marker"))"
    fi
    cat "$LH_ROOT"/c?.err > "$out"
    lh_assert_contains "local host: a waiting run emits lock/waiting" "$out" \
        '"phase":"lock","status":"waiting"'

    # 5. --local goes through the local host
    # shellcheck disable=SC2016  # expands in the host's shell
    lh "$proj" run --local 'echo "from=$FROM_SETUP"' > "$out" 2> "$err"
    lh_assert_contains "local host: --local gets setup_commands" "$out" "from=setup-value"
    lh_assert_contains "local host: --local reports host dev" "$err" '"host":"dev"'
    lh_assert_contains "local host: --local reports local_flag" "$err" '"local_reason":"local_flag"'

    # 7. Other commands
    lh "$proj" status > "$out" 2>&1
    lh_assert_contains "local host: status has in_place_hosts" "$out" '"in_place_hosts"'
    lh_assert_line "local host: status lists dev in_place_hosts" "$out" '^ +"dev"$'
    lh "$proj" monitor --once --json > "$out" 2>&1
    lh_assert_contains "local host: monitor --once includes dev" "$out" '"name": "dev"'
    run_test "local host: doctor exits 0" 0 lh "$proj" doctor
    lh "$proj" doctor > "$out" 2>&1
    if grep -qi 'ssh' "$out"; then
        log_fail "local host: doctor mentions SSH"
        grep -i ssh "$out" | head -3 | sed 's/^/  /'
    else
        log_pass "local host: doctor has no SSH check"
    fi
    run_test_contains "local host: setup dev is a config error" "CONFIG_" 1 \
        lh "$proj" setup dev
    run_test_contains "local host: sync --host dev is a config error" "CONFIG_" 1 \
        lh "$proj" sync --host dev

    # 8 + 9. A held lock: interrupt a waiter, then unlock it
    # Background jobs the test signals or kills are started inline, not through
    # lh: a function call in the background adds a shell, so $! would not be rr.
    (cd "$proj" && HOME="$LH_HOME" USERPROFILE="$LH_HOME" exec "$RR_BIN" run 'sleep 10') > /dev/null 2>&1 &
    LH_PIDS="$LH_PIDS $!"
    if ! lh_wait_for "$LH_ROOT/locks/rr.lock/info.json" "{"; then
        log_fail "local host: holder never took the lock"
        return
    fi

    (cd "$proj" && HOME="$LH_HOME" USERPROFILE="$LH_HOME" exec "$RR_BIN" run true) > "$out" 2> "$err" &
    local waiter=$! waiter_exit=0
    LH_PIDS="$LH_PIDS $waiter"
    if lh_wait_for "$err" '"phase":"lock","status":"waiting"'; then
        kill -INT "$waiter"
        wait "$waiter" || waiter_exit=$?
        if [[ "$waiter_exit" -eq 130 ]]; then
            log_pass "local host: SIGINT while waiting exits 130"
        else
            log_fail "local host: SIGINT while waiting exited $waiter_exit (want 130)"
        fi
        cat "$out" "$err" > "$LH_ROOT/both"
        lh_assert_contains "local host: SIGINT reports INTERRUPTED" "$LH_ROOT/both" "INTERRUPTED"
    else
        log_fail "local host: waiter never emitted lock/waiting"
        kill "$waiter" 2>/dev/null
    fi

    lh "$proj" unlock dev > "$out" 2>&1
    lh_assert_contains "local host: unlock releases a held lock" "$out" '"released": 1'

    # 6. Without a local host, --local runs bare and reports host "local"
    LH_HOME="$LH_ROOT/home2"
    mkdir -p "$LH_HOME"
    lh "$proj" run --local 'echo bare' > "$out" 2> "$err"
    lh_assert_contains "local host: no local host reports host local" "$err" '"host":"local"'
}

# --- Host slots (no SSH needed) ----------------------------------------------
# Runs from several directories on one local host with slots, in the same kind of
# temp HOME as the local host section.

# Start a run of SCRIPT in DIR in the background, as the last entry of LH_PIDS.
# It leaves a start and an end line for NAME in $LH_ROOT/marker.
slots_start() {
    local dir="$1" name="$2" seconds="$3"
    shift 3
    lh "$dir" run "$@" "echo start $name \$RR_SLOT/\$RR_SLOTS >> '$LH_ROOT/marker'; sleep $seconds; echo end $name >> '$LH_ROOT/marker'" \
        > "$LH_ROOT/$name.out" 2> "$LH_ROOT/$name.err" &
    LH_PIDS="$LH_PIDS $!"
}

# Wait for everything in LH_PIDS and say whether all of it succeeded.
slots_wait() {
    local name="$1" pid failed=0
    for pid in $LH_PIDS; do
        wait "$pid" || failed=$((failed + 1))
    done
    LH_PIDS=""
    if [[ "$failed" -eq 0 ]]; then
        log_pass "$name"
    else
        log_fail "$name ($failed failed)"
        head -c 1200 "$LH_ROOT"/*.err | sed 's/^/  /'
    fi
}

# Assert that the lines of the marker, without slot numbers, are WANT
slots_assert_order() {
    local name="$1" want="$2" got
    got=$(cut -d' ' -f1,2 "$LH_ROOT/marker" | paste -sd, -)
    if [[ "$got" == "$want" ]]; then
        log_pass "$name"
    else
        log_fail "$name (got '$got')"
    fi
}

test_slots() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Testing Host Slots (no SSH)"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

    LH_ROOT=$(mktemp -d)
    LH_HOME="$LH_ROOT/home"
    mkdir -p "$LH_HOME/.rr"
    cat > "$LH_HOME/.rr/config.yaml" << 'EOF'
version: 1
hosts:
  dev:
    local: true
    slots: 2
EOF
    local dir
    for dir in a b c; do
        mkdir -p "$LH_ROOT/$dir"
        cat > "$LH_ROOT/$dir/.rr.yaml" << EOF
version: 1
lock:
  dir: $LH_ROOT/locks
  timeout: 1m
tasks:
  shards:
    run: echo start {shard} >> '$LH_ROOT/marker'; sleep 1; echo end {shard} >> '$LH_ROOT/marker'
    shards: 4
  bench:
    run: echo "bench \$RR_SLOT/\$RR_SLOTS"
    exclusive: true
  suite:
    run: echo "suite \$RR_SLOT/\$RR_SLOTS" {args}
    exclusive: true
    exclusive_with_args: false
EOF
    done
    test_slots_body
    local_host_cleanup
}

test_slots_body() {
    local marker="$LH_ROOT/marker" out="$LH_ROOT/out" err="$LH_ROOT/err"

    # 1. Two directories share the host, and a third run waits for a slot. It looks
    # every 2s, so b goes on for long enough after a.
    : > "$marker"
    slots_start "$LH_ROOT/a" a 4
    lh_wait_for "$marker" "start a" || log_fail "slots: the first run never started"
    slots_start "$LH_ROOT/b" b 10
    lh_wait_for "$marker" "start b" || log_fail "slots: the second run never started"
    slots_start "$LH_ROOT/c" c 0
    lh_wait_for "$LH_ROOT/c.err" '"reason":"full"' || log_fail "slots: the third run never said why it waits"
    lh "$LH_ROOT/c" ps > "$out" 2>&1
    lh_assert_contains "slots: ps has the capacity" "$out" '"slots": 2'
    lh_assert_contains "slots: ps has no free slot" "$out" '"free_slots": 0'
    lh "$LH_ROOT/c" monitor --once --json > "$out" 2>&1
    lh_assert_contains "slots: monitor counts both runs" "$out" '"used_slots": 2'
    slots_wait "slots: three runs succeed"
    slots_assert_order "slots: two overlap and the third comes after one" "start a,start b,end a,start c,end c,end b"
    lh_assert_line "slots: the first has slot 0 of 2" "$marker" '^start a 0/2$'
    lh_assert_line "slots: the second has slot 1 of 2" "$marker" '^start b 1/2$'

    # 2. Two runs of one directory take turns
    : > "$marker"
    slots_start "$LH_ROOT/a" first 3
    lh_wait_for "$marker" "start first" || log_fail "slots: the first run never started"
    slots_start "$LH_ROOT/a" second 0
    slots_wait "slots: two runs of one directory succeed"
    slots_assert_order "slots: runs of one directory don't overlap" "start first,end first,start second,end second"
    lh_assert_contains "slots: the second says why it waits" "$LH_ROOT/second.err" '"reason":"same_dir"'

    # 3. An exclusive run waits for the others and has the host alone
    : > "$marker"
    slots_start "$LH_ROOT/a" shared 3
    lh_wait_for "$marker" "start shared" || log_fail "slots: the sharing run never started"
    slots_start "$LH_ROOT/b" alone 1 --exclusive
    slots_wait "slots: a sharing and an exclusive run succeed"
    slots_assert_order "slots: an exclusive run doesn't overlap" "start shared,end shared,start alone,end alone"
    lh_assert_line "slots: an exclusive run has slot 0 of 1" "$marker" '^start alone 0/1$'
    lh "$LH_ROOT/a" bench > "$out" 2> "$err"
    lh_assert_line "slots: exclusive works in the config" "$out" '^bench 0/1$'
    lh "$LH_ROOT/a" suite > "$out" 2> "$err"
    lh_assert_line "slots: a whole suite has the host alone" "$out" '^suite 0/1$'
    lh "$LH_ROOT/a" suite some_test > "$out" 2> "$err"
    lh_assert_line "slots: a few tests of it share the host" "$out" '^suite 0/2 some_test$'

    # 4. Shards fill the slots
    : > "$marker"
    run_test "slots: a sharded task succeeds" 0 lh "$LH_ROOT/a" shards
    if [[ "$(head -2 "$marker" | cut -d' ' -f1 | paste -sd, -)" == "start,start" ]]; then
        log_pass "slots: two shards run at once"
    else
        log_fail "slots: shards ran one at a time ($(paste -sd, "$marker"))"
    fi

    # 5. unlock --slot releases one run and leaves the other
    : > "$marker"
    slots_start "$LH_ROOT/a" stays 8
    lh_wait_for "$marker" "start stays" || log_fail "slots: the first run never started"
    lh "$LH_ROOT/b" run 'sleep 8' > /dev/null 2>&1 &
    LH_PIDS="$LH_PIDS $!"
    if ! lh_wait_for_slots 2; then log_fail "slots: the second run never took a slot"; fi
    lh "$LH_ROOT/b" unlock dev --slot 1 > "$out" 2>&1
    lh_assert_contains "slots: unlock --slot releases one run" "$out" '"released": 1'
    lh "$LH_ROOT/c" ps > "$out" 2>&1
    lh_assert_contains "slots: the other run keeps its slot" "$out" '"free_slots": 1'
}

# Wait until N slots are taken, up to ~10s.
lh_wait_for_slots() {
    local want="$1" i
    for ((i = 0; i < 100; i++)); do
        [[ "$(find "$LH_ROOT/locks/rr.lock/runs" -name 'slot.*' 2>/dev/null | wc -l)" -eq "$want" ]] && return 0
        sleep 0.1
    done
    return 1
}

# Print summary
print_summary() {
    echo ""
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo "Test Summary"
    echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
    echo ""
    echo -e "  ${GREEN}Passed:${NC}  $PASSED"
    echo -e "  ${RED}Failed:${NC}  $FAILED"
    echo -e "  ${YELLOW}Skipped:${NC} $SKIPPED"
    echo ""

    local total=$((PASSED + FAILED))
    if [[ $FAILED -eq 0 ]]; then
        echo -e "${GREEN}All $total tests passed!${NC}"
        return 0
    else
        echo -e "${RED}$FAILED of $total tests failed${NC}"
        return 1
    fi
}

# Cleanup
cleanup() {
    local_host_cleanup
    if [[ -n "$RR_BIN"&& -f "$RR_BIN" ]]; then
        rm -f "$RR_BIN"
        rmdir "$(dirname "$RR_BIN")" 2>/dev/null || true
    fi
}

# Main
main() {
    # Parse arguments
    while [[ $# -gt 0 ]]; do
        case $1 in
            --quick)
                QUICK_MODE=true
                shift
                ;;
            --verbose)
                VERBOSE=true
                shift
                ;;
            --help|-h)
                usage
                exit 0
                ;;
            *)
                echo "Unknown option: $1"
                usage
                exit 1
                ;;
        esac
    done

    trap cleanup EXIT

    echo ""
    echo "╔══════════════════════════════════════════════════════════════════╗"
    echo "║              rr End-to-End CLI Test Suite                        ║"
    echo "╚══════════════════════════════════════════════════════════════════╝"
    echo ""

    if $QUICK_MODE; then
        log_info "Running in quick mode (skipping slow tests)"
    fi

    # Change to project root
    cd "$(dirname "$0")/.." || exit 1

    # Build and run tests
    build_binary

    test_basic_commands
    test_global_flags
    test_tasks_command
    test_doctor_command
    test_status_command
    test_host_command
    test_logs_command
    test_completion_command
    test_init_command
    test_host_add_command
    test_unlock_command
    test_logs_clean_command
    test_setup_command
    test_json_output
    test_config_flag
    test_local_flag
    test_sync_command
    test_exec_command
    test_run_command
    test_task_execution
    test_parallel_execution
    test_parallel_flags
    test_sharded_task
    test_ps_command
    test_hook_command
    test_task_dependencies
    test_from_flag
    test_multi_step_tasks
    test_task_arguments
    test_error_cases
    test_local_host
    test_slots

    print_summary
}

main "$@"
