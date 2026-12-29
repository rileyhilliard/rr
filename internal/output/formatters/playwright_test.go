package formatters

import (
	"strings"
	"testing"

	"github.com/rileyhilliard/rr/internal/output"
	"github.com/stretchr/testify/assert"
)

var (
	playwrightDiscountFailure = output.TestFailure{
		TestName: "[chromium] > checkout > totals > applies the discount",
		File:     "tests/cart.spec.ts",
		Line:     10,
		Message: "Error: expect(received).toBe(expected) // Object.is equality\n\n" +
			"Expected: 80\nReceived: 90",
	}
	playwrightAccountFailure = output.TestFailure{
		TestName: "[chromium] > sign-up > creates the account",
		File:     "tests/serial.spec.ts",
		Line:     7,
		Message:  "Error: server said no\n  status: 500",
	}
	// A timeout has no failing line, so it's located by its declaration.
	playwrightTimeoutFailure = output.TestFailure{
		TestName: "[chromium] > times out",
		File:     "tests/serial.spec.ts",
		Line:     12,
		Message:  "Test timeout of 100ms exceeded.",
	}
)

// The fixtures are real logs of one suite run with --retries=1: 1 test passes,
// 1 is flaky, 3 fail, 1 is skipped, and 2 don't run because an earlier test of
// their serial group failed. Flaky tests get a failure block too.
func TestPlaywright_Reporters(t *testing.T) {
	tests := []struct {
		reporter string
		fixture  string
		failures []output.TestFailure
	}{
		{
			reporter: "list",
			fixture:  "playwright-list.txt",
			failures: []output.TestFailure{playwrightDiscountFailure, playwrightAccountFailure, playwrightTimeoutFailure},
		},
		{
			reporter: "dot",
			fixture:  "playwright-dot.txt",
			failures: []output.TestFailure{playwrightDiscountFailure, playwrightAccountFailure, playwrightTimeoutFailure},
		},
		{
			// Prints each block as soon as its test is done, between progress lines.
			reporter: "line, in color",
			fixture:  "playwright-line-color.txt",
			failures: []output.TestFailure{playwrightAccountFailure, playwrightDiscountFailure, playwrightTimeoutFailure},
		},
	}

	for _, tt := range tests {
		t.Run(tt.reporter, func(t *testing.T) {
			assert.Equal(t, Outcome{
				Summary:  &TestSummary{Passed: 2, Failed: 3, Skipped: 3},
				Failures: tt.failures,
			}, ParseRunOutcome("bunx playwright test", "", readFixture(t, tt.fixture)))
		})
	}
}

const playwrightHelperBlock = `  1) tests/a.spec.ts:8:1 › fails in a helper ───────────────────────────────────

    TypeError: bad input

       at tests/helper.ts:1

    > 1 | export function boom() { throw new TypeError('bad input'); }
        |                                ^
      2 |
        at boom (/home/dev/shop/tests/helper.ts:1:32)
        at /home/dev/shop/tests/a.spec.ts:8:35

    Error Context: test-results/a-fails-in-a-helper/error-context.md

`

const playwrightHelperSummary = `  1 failed
    tests/a.spec.ts:8:1 › fails in a helper ────────────────────────────────────
`

func TestPlaywright_Outcome(t *testing.T) {
	// The error comes from a helper, so the test file's own line is reported.
	helperFailure := output.TestFailure{
		TestName: "fails in a helper", File: "tests/a.spec.ts", Line: 8, Message: "TypeError: bad input",
	}

	tests := []struct {
		name string
		log  string
		want Outcome
	}{
		{
			name: "passing shard",
			log: "\nRunning 2 tests using 2 workers, shard 2 of 3\n\n" +
				"  ✓  1 [chromium] › tests/cart.spec.ts:3:1 › adds an item (2ms)\n" +
				"  ✓  2 [firefox] › tests/cart.spec.ts:3:1 › adds an item (2ms)\n\n" +
				"  2 passed (297ms)\n",
			want: Outcome{Summary: &TestSummary{Passed: 2}, Failures: []output.TestFailure{}},
		},
		{
			name: "no project, error thrown in a helper",
			log:  "\nRunning 1 test using 1 worker\n\n" + playwrightHelperBlock + playwrightHelperSummary,
			want: Outcome{Summary: &TestSummary{Failed: 1}, Failures: []output.TestFailure{helperFailure}},
		},
		{
			name: "two reporters list a failure once",
			log: "\nRunning 1 test using 1 worker\n\nRunning 1 test using 1 worker\n\n" +
				playwrightHelperBlock + playwrightHelperBlock + playwrightHelperSummary + playwrightHelperSummary,
			want: Outcome{Summary: &TestSummary{Failed: 1}, Failures: []output.TestFailure{helperFailure}},
		},
		{
			name: "repeated tests are separate failures",
			log: "\nRunning 2 tests using 2 workers\n\n" + playwrightHelperBlock +
				strings.Replace(playwrightHelperBlock, "1)", "2)", 1) + "  2 failed\n" +
				"    tests/a.spec.ts:8:1 › fails in a helper ──\n    tests/a.spec.ts:8:1 › fails in a helper ──\n",
			want: Outcome{Summary: &TestSummary{Failed: 2}, Failures: []output.TestFailure{helperFailure, helperFailure}},
		},
		{
			name: "killed before the summary has failures but no counts",
			log:  "\nRunning 9 tests using 1 worker\n\n[1/9] tests/a.spec.ts:8:1 › fails in a helper\n" + playwrightHelperBlock,
			want: Outcome{Failures: []output.TestFailure{helperFailure}},
		},
		{
			name: "killed inside a failure block",
			log: "\nRunning 1 test using 1 worker\n\n  1) tests/a.spec.ts:8:1 › fails in a helper ──\n\n" +
				"    TypeError: bad input\n",
			want: Outcome{Failures: []output.TestFailure{helperFailure}},
		},
		{
			name: "every soft assertion, without the failing step in the name",
			log: "\nRunning 1 test using 1 worker\n\n" +
				"  1) tests/a.spec.ts:3:1 › pays › open the cart ──────\n\n" +
				"    Error: first\n\n    > 4 |   expect.soft(1).toBe(2);\n        |                  ^\n" +
				"        at /home/dev/shop/tests/a.spec.ts:4:18\n\n" +
				"    Error: second\n\n    > 5 |   expect.soft(1).toBe(3);\n        |                  ^\n" +
				"        at /home/dev/shop/tests/a.spec.ts:5:18\n\n" +
				"    attachment #1: notes (text/plain) ──────\n    hello\n    ──────\n\n" +
				"  1 failed\n    tests/a.spec.ts:3:1 › pays ──────\n",
			want: Outcome{
				Summary: &TestSummary{Failed: 1},
				Failures: []output.TestFailure{
					{TestName: "pays", File: "tests/a.spec.ts", Line: 4, Message: "Error: first\n\nError: second"},
				},
			},
		},
		{
			name: "stopped early: interrupted tests aren't failures",
			log: "\nRunning 16 tests using 6 workers\n\n" + playwrightHelperBlock +
				strings.NewReplacer("1)", "2)", "fails in a helper", "was cut off").Replace(playwrightHelperBlock) +
				playwrightHelperSummary +
				"  1 interrupted\n    tests/a.spec.ts:8:1 › was cut off ──────\n" +
				"  13 did not run\n  1 passed (279ms)\n" +
				"  1 error was not a part of any test, see above for details\n",
			want: Outcome{
				Summary:  &TestSummary{Passed: 1, Failed: 1, Skipped: 14, Errors: 1},
				Failures: []output.TestFailure{helperFailure},
			},
		},
		{
			name: "a passing run doesn't hide the failure of the one before it",
			log: "\nRunning 1 test using 1 worker\n\n" + playwrightHelperBlock + playwrightHelperSummary +
				"\nRunning 3 tests using 1 worker\n\n  3 passed (1.2s)\n",
			want: Outcome{Summary: &TestSummary{Passed: 3, Failed: 1}, Failures: []output.TestFailure{helperFailure}},
		},
		{
			name: "a file that fails to load after a run that passed",
			log: "\nRunning 3 tests using 1 worker\n\n  3 passed (1.2s)\n" +
				"Error: Cannot find module './nope'\n\n   at tests/b.spec.ts:1\n\nError: No tests found.\n",
			want: Outcome{
				Summary: &TestSummary{Passed: 3, Errors: 1},
				Failures: []output.TestFailure{{
					TestName: "tests/b.spec.ts", File: "tests/b.spec.ts", Line: 1, Message: "Error: Cannot find module './nope'",
					TestFileUnknown: true,
				}},
			},
		},
		{
			name: "no test matches -g",
			log:  "Error: No tests found\n\n",
			want: Outcome{Summary: &TestSummary{NoTests: true}, Failures: []output.TestFailure{}, NoTests: true},
		},
		{
			name: "no file matches the arguments",
			log:  "Error: No tests found.\nMake sure that arguments are regular expressions matching test files.\n",
			want: Outcome{Summary: &TestSummary{NoTests: true}, Failures: []output.TestFailure{}, NoTests: true},
		},
		{
			name: "a file that fails to load is an error, not an empty run",
			log: "Error: Cannot find module './nope'\nRequire stack:\n- /home/dev/shop/tests/b.spec.ts\n\n" +
				"   at tests/b.spec.ts:1\n\n> 1 | import './nope';\n    | ^\n" +
				"    at Object.<anonymous> (/home/dev/shop/tests/b.spec.ts:1:1)\nError: No tests found.\n",
			want: Outcome{
				Summary: &TestSummary{Errors: 1},
				Failures: []output.TestFailure{{
					TestName: "tests/b.spec.ts", File: "tests/b.spec.ts", Line: 1,
					Message:         "Error: Cannot find module './nope'\nRequire stack:\n- /home/dev/shop/tests/b.spec.ts",
					TestFileUnknown: true,
				}},
			},
		},
		{
			name: "--list runs nothing and reports nothing",
			log:  "Listing tests:\n  [chromium] › cart.spec.ts:3:1 › adds an item\nTotal: 1 test in 1 file\n",
			want: Outcome{Failures: []output.TestFailure{}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseRunOutcome("npx playwright test", "", []byte(tt.log)))
		})
	}
}
