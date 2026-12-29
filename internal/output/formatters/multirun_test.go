package formatters

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/rileyhilliard/rr/internal/output"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	vitestStart   = " RUN  v5.0.2 /repo\n"
	vitestPass    = vitestStart + " Test Files  1 passed (1)\n      Tests  19 passed (19)\n"
	vitestEmpty   = vitestStart + "No test files found, exiting with code 0\n"
	vitestLate    = "No test files found, exiting with code 1\nfilter: missing\n\n" + vitestStart // stderr first
	vitestSkipped = vitestStart + " Test Files  1 skipped (1)\n      Tests  3 skipped (3)\n"
	vitestFailure = vitestStart + "⎯⎯⎯ Failed Tests 1 ⎯⎯⎯\n FAIL  tests/a.test.ts > s > fails\n" +
		"AssertionError: expected 1 to be 2\n ❯ tests/a.test.ts:4:13\n⎯⎯⎯⎯⎯[1/1]⎯\n" +
		" Test Files  1 failed (1)\n      Tests  1 failed | 2 passed (3)\n"
	vitestLoadError = vitestStart + "⎯⎯⎯ Failed Suites 1 ⎯⎯⎯\n FAIL  tests/b.test.ts [ tests/b.test.ts ]\n" +
		"Error: bad import\n ❯ tests/b.test.ts:3:5\n⎯⎯⎯⎯⎯[1/1]⎯\n Test Files  1 failed (1)\n      Tests  no tests\n"
	jestPass = "Test Suites: 1 passed, 1 total\nTests:       5 passed, 5 total\n"
)

func TestParseRunOutcome_SeveralRuns(t *testing.T) {
	node := string(readFixture(t, "nodetest-pass.txt"))
	goFailure := string(readFixture(t, "gotest-failure.txt"))
	bun := string(readFixture(t, "buntest.txt"))
	vitest134 := vitestStart + " Test Files  8 passed (8)\n      Tests  134 passed (134)\n"
	tty := strings.NewReplacer(" RUN ", "\x1b[46m RUN \x1b[49m", "\n", "\r\n")
	tests := []struct {
		name, command, log string
		want               TestSummary
	}{
		{"two Vitest runs", "vitest run a && vitest run b",
			vitestStart + " Test Files  16 passed (16)\n      Tests  218 passed (218)\n" + vitestPass, TestSummary{Passed: 237}},
		{"Vitest then node", "vitest run && node --test", vitest134 + node, TestSummary{Passed: 140}},
		{"node then Vitest", "node --test && vitest run", node + vitest134, TestSummary{Passed: 140}},
		{"three runs", "vitest run a && node --test && vitest run b", vitestPass + node + vitest134, TestSummary{Passed: 159}},
		{"pytest then Vitest", "pytest && vitest run",
			"===== test session starts =====\ncollected 3 items\n===== 3 passed in 0.10s =====\n" + vitestPass, TestSummary{Passed: 22}},
		{"go test then Vitest", "go test -v ./... && vitest run",
			"=== RUN   TestRun\n--- PASS: TestRun (0.00s)\nok  \texample\t0.002s\n" + vitestPass, TestSummary{Passed: 20}},
		{"Jest twice", "jest a && jest b", jestPass + "Test Suites: 1 passed, 1 total\nTests: 2 passed, 2 total\n", TestSummary{Passed: 7}},
		{"Jest same counts after test output", "jest a && jest b", jestPass + "PASS src/b.test.ts\n" + jestPass, TestSummary{Passed: 10}},
		{"Jest same counts after individual tests", "jest a && jest b", jestPass + "  ✓ adds (3ms)\n" + jestPass, TestSummary{Passed: 10}},
		{"repeated summary", "jest", jestPass + "\n" + jestPass, TestSummary{Passed: 5}},
		{"same counts after RUN", "vitest run a && vitest run b", vitestPass + vitestPass, TestSummary{Passed: 38}},
		{"RERUN replaces only second", "vitest run a && vitest b", vitestPass + vitestFailure +
			" RERUN  tests/a.test.ts x1\n Test Files  1 passed (1)\n      Tests  3 passed (3)\n", TestSummary{Passed: 22}},
		{"empty then passes", "vitest run missing; vitest run b", vitestEmpty + vitestPass, TestSummary{Passed: 19}},
		{"empty last", "vitest run a; vitest run missing", vitestPass + vitestEmpty, TestSummary{Passed: 19}},
		{"filter missed then passes", "vitest run -t missing && vitest run b", vitestSkipped + vitestPass, TestSummary{Passed: 19, Skipped: 3}},
		{"filter only on first", "vitest run -t missing && vitest run b", vitestSkipped + vitestSkipped, TestSummary{Skipped: 6}},
		{"empty with its header last", "vitest run missing", vitestLate, TestSummary{NoTests: true}},
		{"empty with its header last, then passes", "vitest run missing; vitest run b", vitestLate + vitestPass, TestSummary{Passed: 19}},
		{"cut short after an empty run", "vitest run missing; vitest run b", vitestLate + vitestStart, TestSummary{NoTests: true, Incomplete: true}},
		{"both empty", "vitest run -t missing; vitest run missing", vitestSkipped + vitestEmpty, TestSummary{Skipped: 3, NoTests: true}},
		{"intentional zero only on first", "pytest --collect-only; vitest run missing",
			"collected 0 items\n===== no tests ran in 0.05s =====\n" + vitestEmpty, TestSummary{NoTests: true}},
		{"colors and CRLF", "vitest run && node --test", tty.Replace(vitest134 + node), TestSummary{Passed: 140}},
		{"npm script", "npm test", "> vitest run && node --test\n" + vitest134 + node, TestSummary{Passed: 140}},
		{"bun script", "bun run test", "$ node --test && vitest run\n" + node + vitestPass, TestSummary{Passed: 25}},
		{"script filters only Vitest", "npm test", "> node --test && vitest run -t missing\n" +
			"✔ test/cart.test.js (41.1ms)\n" + nodeTotals("1", "0") + vitestSkipped, TestSummary{Passed: 1, Skipped: 3}},
		{"node filter after Vitest", "vitest run && node --test --test-only",
			vitestPass + "✔ test/cart.test.js (41.1ms)\n" + nodeTotals("1", "0"), TestSummary{Passed: 19}},
		{"ambiguous", "make test", bun + vitestPass, TestSummary{Passed: 19, Incomplete: true}},
		{"unnamed Go run", "vitest run", goFailure + vitestPass, TestSummary{Passed: 19, Incomplete: true}},
		{"cut short", "vitest run a && vitest run b", vitestPass + vitestStart, TestSummary{Passed: 19, Incomplete: true}},
		{"missing first counts", "vitest run a; vitest run b", vitestStart + vitestPass, TestSummary{Passed: 19, Incomplete: true}},
		{"cut short after some files", "vitest run a; vitest run b", vitestPass + vitestStart + " ✓ src/a.test.ts (12 tests) 5ms\n ❯ src/b.test.ts (3 tests | 1 failed) 9ms\n", TestSummary{Passed: 19, Incomplete: true}},
		{"per-test fallback", "vitest run a && vitest run b", vitestPass + vitestStart + "  ✓ adds (2ms)\n", TestSummary{Passed: 20}},
		{"node cut short", "vitest run && node --test", vitestPass + "TAP version 13\n# Subtest: adds\n", TestSummary{Passed: 19, Incomplete: true}},
		{"node spec cut short", "vitest run && node --test", vitestPass + "✔ adds (0.3ms)\n", TestSummary{Passed: 19, Incomplete: true}},
		{"build line after a node run", "node --test a && make build && node --test b", node + "✔ Built client (300ms)\nbuild failed\n", TestSummary{Passed: 6}},
		{"second node run cut short", "node --test a; node --test b", node + "✔ adds (0.3ms)\n✔ subs (0.3ms)\n", TestSummary{Passed: 6, Incomplete: true}},
		{"node results after the totals", "node --test a", node + "✔ adds (0.3ms)\n", TestSummary{Passed: 6}},
		{"pytest per-test fallback", "vitest run && pytest -v", vitestPass + "a.py::test_x PASSED [100%]\n", TestSummary{Passed: 20}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseRunOutcome(tt.command, "", []byte(tt.log))
			assert.Equal(t, &tt.want, got.Summary)
			assert.Empty(t, got.Failures)
			assert.Equal(t, tt.want.NoTests, got.NoTests)
			assert.False(t, got.PipedExitCode)
		})
	}
}

// Vitest's lines per file aren't tests.
func TestParseRunOutcome_VitestCutShort(t *testing.T) {
	log := " RUN  v3.2.4 /repo\n\n ✓ src/a.test.ts (12 tests) 5ms\n ✓ |unit| src/b.test.ts  (30 tests | 2 skipped) 9ms\n ✓ src/c.test.ts (1 test) 1ms\n"
	assert.Nil(t, ParseRunOutcome("vitest run", "", []byte(log)).Summary)
}

// A test's own name can end like a line for a file.
func TestParseRunOutcome_TestNamedLikeAFile(t *testing.T) {
	jest := "  ✓ handles a batch (3 tests) (5 ms)\n  ✓ adds (2 ms)\n"
	assert.Equal(t, &TestSummary{Passed: 2}, ParseRunOutcome("jest", "", []byte(jest)).Summary)
	verbose := " RUN  v3.2.4 /repo\n\n ✓ src/a.test.ts > handles a batch (3 tests) 5ms\n ✓ src/a.test.ts > adds 1ms\n"
	assert.Equal(t, &TestSummary{Passed: 2}, ParseRunOutcome("vitest run", "", []byte(verbose)).Summary)
}

func TestParseRunOutcome_FailuresAcrossRuns(t *testing.T) {
	assertion := output.TestFailure{TestName: "s > fails", File: "tests/a.test.ts", Line: 4, Message: "AssertionError: expected 1 to be 2"}
	load := output.TestFailure{TestName: "tests/b.test.ts", File: "tests/b.test.ts", Line: 3, Message: "Error: bad import"}
	node := output.TestFailure{TestName: "cart > pays", File: "test/cart.test.js", Line: 5, Message: "Error: declined"}
	tests := []struct {
		name, command, log string
		want               Outcome
	}{
		{"first failed", "vitest run a | cat; vitest run b", vitestFailure + vitestPass,
			Outcome{Summary: &TestSummary{Passed: 21, Failed: 1}, Failures: []output.TestFailure{assertion}, PipedExitCode: true}},
		{"last failed", "vitest run a && vitest run b", vitestPass + vitestFailure,
			Outcome{Summary: &TestSummary{Passed: 21, Failed: 1}, Failures: []output.TestFailure{assertion}}},
		{"file failed to load", "vitest run a; vitest run b", vitestLoadError + vitestPass,
			Outcome{Summary: &TestSummary{Passed: 19, Errors: 1}, Failures: []output.TestFailure{load}}},
		{"log order", "vitest run a; node --test; vitest run b", vitestLoadError + nodeSpecRun + vitestFailure,
			Outcome{Summary: &TestSummary{Passed: 2, Failed: 2, Errors: 1}, Failures: []output.TestFailure{load, node, assertion}}},
		{"Jest failure then pass", "jest a; jest b", "FAIL src/a.test.ts\n  ● s › fails\n    expected 1\n" +
			"Test Suites: 1 failed, 1 total\nTests: 1 failed, 1 total\nPASS src/b.test.ts\n" + jestPass,
			Outcome{Summary: &TestSummary{Passed: 5, Failed: 1}, Failures: []output.TestFailure{{TestName: "s › fails", File: "src/a.test.ts", Message: "    expected 1"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseRunOutcome(tt.command, "", []byte(tt.log))
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want.PipedExitCode, got.HidesFailure(0))
			assert.False(t, got.HidesFailure(1))
		})
	}
}

func TestParseRunOutcome_NestedRunners(t *testing.T) {
	bun := string(readFixture(t, "buntest.txt"))
	playwright := string(readFixture(t, "playwright-list.txt"))
	tests := []struct {
		name, command, log string
	}{
		{"Vitest runs Bun", "bun run test", vitestStart + bun + " Test Files  1 passed (1)\n      Tests  1 passed (1)\n"},
		{"Vitest runs pytest", "make test", vitestStart + pytestFailureLog + " Test Files  1 passed (1)\n      Tests  1 passed (1)\n"},
		{"Jest runs Playwright", "npm test", "PASS src/a.test.ts\n" + playwright + "Tests: 1 passed, 1 total\n"},
		{"Go prints Bun", "make test", "=== RUN   TestRun\n" + bun + "--- PASS: TestRun (0.00s)\nok  \texample\t0.002s\n"},
		{"pytest runs node", "make test", "===== test session starts =====\n" + nodeSpecRun + "===== 1 passed in 0.10s =====\n"},
		{"Bun runs Vitest", "npm test", "bun test v1.4.2 (744846f84)\n" + vitestFailure + " 1 pass\n 0 fail\nRan 1 test across 1 file. [8.00ms]\n"},
		{"even when the script names both", "npm test", "> vitest run && bun test\n" + vitestStart + bun + " Test Files  1 passed (1)\n      Tests  1 passed (1)\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseRunOutcome(tt.command, "", []byte(tt.log))
			assert.Equal(t, &TestSummary{Passed: 1}, got.Summary)
			assert.Empty(t, got.Failures)
			assert.False(t, got.NoTests)
		})
	}

	// Without an outer start line the same logs could be command chains.
	for name, log := range map[string]string{
		"Vitest after Bun":      bun + " Test Files  1 passed (1)\n      Tests  1 passed (1)\n",
		"Jest after Playwright": playwright + "PASS src/a.test.ts\nTests: 1 passed, 1 total\n",
		"pytest after node":     nodeSpecRun + "===== test session starts =====\ncollected 1 item\n===== 1 passed in 0.10s =====\n",
	} {
		t.Run(name, func(t *testing.T) {
			got := ParseRunOutcome("make test", "", []byte(log))
			assert.Equal(t, &TestSummary{Passed: 1, Incomplete: true}, got.Summary)
			assert.Empty(t, got.Failures)
		})
	}
}

func TestParseRunOutcome_IncompleteTotal(t *testing.T) {
	full := ParseRunOutcome("vitest run", "", []byte(vitestPass))
	partial := ParseRunOutcome("vitest run a; vitest run b", "", []byte(vitestPass+vitestStart))
	total, ok := TotalSummary([]Outcome{partial, full})
	require.True(t, ok)
	assert.Equal(t, TestSummary{Passed: 38, Incomplete: true}, total)
	data, err := json.Marshal(total)
	require.NoError(t, err)
	assert.JSONEq(t, `{"passed":38,"failed":0,"skipped":0,"errors":0,"incomplete":true}`, string(data))
	data, err = json.Marshal(full.Summary)
	require.NoError(t, err)
	assert.JSONEq(t, `{"passed":19,"failed":0,"skipped":0,"errors":0}`, string(data))
}

// Two runs the command names are both counted, whatever else is in the log.
func TestParseRunOutcome_NamedRunsAreKept(t *testing.T) {
	node := string(readFixture(t, "nodetest-pass.txt"))
	const quietPytest = ".F                                                       [100%]\n" +
		"=================================== FAILURES ===================================\n" +
		"___________________________________ test_pay ___________________________________\n\n" +
		"    def test_pay():\n>       assert 1 == 2\nE       assert 1 == 2\n\ntests/test_pay.py:5: AssertionError\n" +
		"%s=========================== short test summary info ============================\n" +
		"FAILED tests/test_pay.py::test_pay - assert 1 == 2\n1 failed, 1 passed in 0.02s\n"
	quiet := strings.Replace(quietPytest, "%s", "", 1)
	quietWithVitest := strings.Replace(quietPytest, "%s", "----------------------------- Captured stdout call -----------------------------\n"+vitestPass, 1)
	assertion := output.TestFailure{TestName: "s > fails", File: "tests/a.test.ts", Line: 4, Message: "AssertionError: expected 1 to be 2"}
	pay := output.TestFailure{TestName: "test_pay", File: "tests/test_pay.py", Line: 5, Message: "assert 1 == 2"}
	tests := []struct {
		name, command, log string
		summary            TestSummary
		failures           []output.TestFailure
	}{
		{"quiet pytest after Vitest", "vitest run && pytest -q", vitestPass + quiet, TestSummary{Passed: 20, Failed: 1}, []output.TestFailure{pay}},
		{"quiet pytest prints a Vitest report", "pytest -q", quietWithVitest, TestSummary{Passed: 1, Failed: 1}, []output.TestFailure{pay}},
		{"a banner like node's", "echo '▶ unit'; vitest run; echo '▶ node'; node --test",
			"▶ unit\n" + vitestFailure + "▶ node\n" + node, TestSummary{Passed: 8, Failed: 1}, []output.TestFailure{assertion}},
		{"a build line like node's", "npm run build && vitest run && vitest run b && node --test",
			"✔ Built client (300ms)\n" + vitestPass + vitestPass + node, TestSummary{Passed: 44}, nil},
		{"a banner before one run", "make test", "▶ unit\n" + vitestPass, TestSummary{Passed: 19}, nil},
		{"a script's PASS before one run", "vitest run", "PASS  lint\n" + vitestPass, TestSummary{Passed: 19}, nil},
		{"a script's PASS after one run", "vitest run", vitestPass + "PASS  lint\n", TestSummary{Passed: 19}, nil},
		{"a Jest summary printed by Vitest", "vitest run", vitestStart + jestPass + strings.TrimPrefix(vitestPass, vitestStart), TestSummary{Passed: 19}, nil},
		{"unnamed runs behind a banner", "make test", "▶ unit\n" + vitestPass + node, TestSummary{Passed: 6, Incomplete: true}, nil},
		{"node's tests run Vitest", "node --test", "✔ adds (0.3ms)\n" + vitestFailure + node, TestSummary{Passed: 6}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseRunOutcome(tt.command, "", []byte(tt.log))
			assert.Equal(t, &tt.summary, got.Summary)
			assert.ElementsMatch(t, tt.failures, got.Failures)
		})
	}
}
