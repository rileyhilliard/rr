package formatters

import (
	"strings"
	"testing"

	"github.com/rileyhilliard/rr/internal/output"
	"github.com/stretchr/testify/assert"
)

// The fixtures are real logs of one suite: 2 tests pass, 1 is skipped, 1 is a
// todo, 3 fail, and a file fails to load, which bun counts as a fourth failure.
// With colors on, bun writes "✗" instead of "(fail)".
func TestBunTest_FullRun(t *testing.T) {
	want := Outcome{
		Summary: &TestSummary{Passed: 2, Failed: 4, Skipped: 2},
		Failures: []output.TestFailure{
			{
				TestName: "checkout > totals > applies the discount", File: "test/cart.test.ts", Line: 10,
				Message: "error: expect(received).toEqual(expected)\n\n" +
					"  {\n-   \"total\": 80,\n+   \"total\": 90,\n  }\n\n- Expected  - 1\n+ Received  + 1",
			},
			{TestName: "checkout > throws", File: "test/cart.test.ts", Line: 16, Message: "error: server said no\n  status: 500"},
			{TestName: "checkout > times out", File: "test/cart.test.ts", Message: "this test timed out after 50ms."},
			{
				TestName: "test/load.test.ts", File: "test/load.test.ts",
				Message: "error: Cannot find module './missing' from '/home/dev/shop/test/load.test.ts'",
			},
		},
	}

	for _, fixture := range []string{"buntest.txt", "buntest-color.txt"} {
		t.Run(fixture, func(t *testing.T) {
			assert.Equal(t, want, ParseRunOutcome("bun test", "", readFixture(t, fixture)))
		})
	}
}

// buntest-errors.txt is a real log of tests that fail in different ways: each
// message and line must come from the error printed right above the test.
func TestBunTest_ErrorKinds(t *testing.T) {
	const file = "test/a.test.ts"
	assert.Equal(t, Outcome{
		Summary: &TestSummary{Passed: 2, Failed: 8},
		Failures: []output.TestFailure{
			{TestName: "type error", File: file, Line: 3, Message: "TypeError: undefined is not an object (evaluating '(void 0).foo')"},
			// Thrown in a helper: the line is the test file's own.
			{TestName: "helper", File: file, Line: 4, Message: "TypeError: bad input"},
			{TestName: "string", File: file, Line: 5, Message: "error: plain"},
			{TestName: "rejects", File: file, Line: 6, Message: "RangeError: too far"},
			{TestName: "done", File: file, Message: "AssertionError: expected 1 assertion, but test ended with 0 assertions"},
			{TestName: "db > (unnamed)", File: file, Line: 9, Message: "error: no database"},
			{TestName: "cause", File: file, Line: 12, Message: "error: outer"},
			{TestName: "waits", File: "test/late.test.ts", Line: 2, Message: "error: late"},
		},
	}, ParseRunOutcome("bun test", "", readFixture(t, "buntest-errors.txt")))
}

const bunFailingRun = `bun test v1.4.2 (744846f84)

test/a.test.ts:
error: expected a card
      at <anonymous> (/home/dev/shop/test/a.test.ts:4:9)
(fail) pays [0.63ms]
`

func TestBunTest_Outcome(t *testing.T) {
	paysFailure := output.TestFailure{TestName: "pays", File: "test/a.test.ts", Line: 4, Message: "error: expected a card"}
	noTests := Outcome{Summary: &TestSummary{NoTests: true}, NoTests: true}

	tests := []struct {
		name    string
		command string
		log     string
		want    Outcome
	}{
		{
			name:    "passing run",
			command: "bun test",
			log:     "bun test v1.4.2 (744846f84)\n\n 1 pass\n 0 fail\n 1 expect() calls\nRan 1 test across 1 file. [8.00ms]\n",
			want:    Outcome{Summary: &TestSummary{Passed: 1}},
		},
		{
			name:    "--bail prints no counts",
			command: "bun test --bail",
			log:     bunFailingRun + "Ran 3 tests across 2 files. [8.00ms]\nBailed out after 1 failure\n",
			want:    Outcome{Failures: []output.TestFailure{paysFailure}},
		},
		{
			name:    "killed before the last line of the summary",
			command: "bun test",
			log:     bunFailingRun + "\n 0 pass\n 1 fail\n",
			want:    Outcome{Failures: []output.TestFailure{paysFailure}},
		},
		{
			name:    "an error the test logged isn't its failure",
			command: "bun test",
			log:     strings.Replace(bunFailingRun, "error: expected", "Error: retrying\n      at retry (/home/dev/shop/src/pay.ts:9:1)\nerror: expected", 1),
			want:    Outcome{Failures: []output.TestFailure{paysFailure}},
		},
		{
			name:    "an error a passing test logged isn't the next test's",
			command: "bun test",
			log:     "bun test v1.4.2 (744846f84)\n\ntest/a.test.ts:\nerror: logged\n(pass) adds\n(fail) pays\n",
			want:    Outcome{Failures: []output.TestFailure{{TestName: "pays", File: "test/a.test.ts"}}},
		},
		{
			name:    "a passing run doesn't hide the failure of the one before it",
			command: "npm test --workspaces",
			log: bunFailingRun + "\n 0 pass\n 1 fail\nRan 1 test across 1 file. [8.00ms]\n" +
				"bun test v1.4.2 (744846f84)\n\n 5 pass\n 0 fail\nRan 5 tests across 1 file. [8.00ms]\n",
			want: Outcome{
				Summary: &TestSummary{Passed: 5, Failed: 1},
				Failures: []output.TestFailure{{
					TestName: "pays", File: "test/a.test.ts", Line: 4, Message: "error: expected a card",
				}},
			},
		},
		{
			name:    "a run after one that bailed out without counts",
			command: "npm test --workspaces",
			log: bunFailingRun + "Ran 1 test across 1 file. [8.00ms]\nBailed out after 1 failure\n" +
				"bun test v1.4.2 (744846f84)\n\n 1 pass\n 0 fail\nRan 1 test across 1 file. [8.00ms]\n",
			want: Outcome{Failures: []output.TestFailure{{
				TestName: "pays", File: "test/a.test.ts", Line: 4, Message: "error: expected a card",
			}}},
		},
		{
			name:    "a run without tests after one that had some",
			command: "npm test --workspaces",
			log: "bun test v1.4.2 (744846f84)\n\n 5 pass\n 0 fail\nRan 5 tests across 1 file. [8.00ms]\n" +
				"bun test v1.4.2 (744846f84)\nerror: 0 test files matching **{.test}.{js} in --cwd=\"/home/dev/shop\"\n",
			want: Outcome{Summary: &TestSummary{Passed: 5}},
		},
		{
			name:    "no file matches the filter",
			command: "bun test typo",
			log:     "bun test v1.4.2 (744846f84)\nThe following filters did not match any test files in --cwd=\"/home/dev/shop\":\n typo\n",
			want:    noTests,
		},
		{
			name:    "no test files",
			command: "bun test",
			log:     "bun test v1.4.2 (744846f84)\nerror: 0 test files matching **{.test,.spec,_test_,_spec_}.{js,ts,jsx,tsx} in --cwd=\"/home/dev/shop\"\n",
			want:    noTests,
		},
		{
			name:    "no tests found",
			command: "bun test",
			log:     "bun test v1.0.0 (822a00c4)\nNo tests found!\n",
			want:    noTests,
		},
		{
			name:    "no test matches -t",
			command: "bun test -t typo",
			log:     "bun test v1.4.2 (744846f84)\n\nerror: regex \"typo\" matched 0 tests. Searched 2 files (skipping 10 tests) [8.00ms]\n",
			want:    noTests,
		},
		{
			name:    "no test matches -t, in a version that skips them all",
			command: "bun test -t typo",
			log:     "bun test v1.1.45 (196621f2)\n\n(skip) adds\n\n 0 pass\n 9 skip\n 0 fail\nRan 9 tests across 2 files. [12.00ms]\n",
			want:    Outcome{Summary: &TestSummary{Skipped: 9, NoTests: true}, NoTests: true},
		},
		{
			name:    "--pass-with-no-tests tolerates it, and it's still reported",
			command: "bun test --pass-with-no-tests typo",
			log:     "bun test v1.4.2 (744846f84)\nThe following filters did not match any test files in --cwd=\"/home/dev/shop\":\n typo\n",
			want:    noTests,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseRunOutcome(tt.command, "", []byte(tt.log)))
		})
	}
}
