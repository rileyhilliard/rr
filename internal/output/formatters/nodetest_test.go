package formatters

import (
	"strings"
	"testing"

	"github.com/rileyhilliard/rr/internal/output"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nodetest-spec.txt and nodetest-tap.txt are real logs of one suite. Of its
// failures one is nested in two suites, one in a parent test, one timed out
// (node counts it as cancelled), and one is a file that failed to load. It also
// has a failing todo test, which is not a failure.
func TestNodeTest_Reporters(t *testing.T) {
	summary := &TestSummary{Passed: 3, Failed: 5, Skipped: 4}

	t.Run("spec", func(t *testing.T) {
		assert.Equal(t, Outcome{
			Summary: summary,
			Failures: []output.TestFailure{
				{TestName: "test/load.test.js", File: "test/load.test.js", Line: 1, Message: "test failed"},
				{
					TestName: "cart > totals > applies the discount", File: "test/math.test.js", Line: 9,
					Message: "AssertionError [ERR_ASSERTION]: Expected values to be strictly equal:\n\n90 !== 80",
				},
				{TestName: "parent > child fails", File: "test/math.test.js", Line: 19, Message: "Error: server said no\n  status: 500"},
				{TestName: "times out", File: "test/math.test.js", Line: 23, Message: "test timed out after 50ms"},
			},
		}, ParseRunOutcome("node --test", "", readFixture(t, "nodetest-spec.txt")))
	})

	t.Run("tap", func(t *testing.T) {
		assert.Equal(t, Outcome{
			Summary: summary,
			Failures: []output.TestFailure{
				{TestName: "test/load.test.js", File: "/home/dev/shop/test/load.test.js", Line: 1, Message: "test failed"},
				{
					TestName: "cart > totals > applies the discount", File: "/home/dev/shop/test/math.test.js", Line: 9,
					Message: "Expected values to be strictly equal:\n\n90 !== 80",
				},
				{TestName: "parent > child fails", File: "/home/dev/shop/test/math.test.js", Line: 19, Message: "server said no\n  status: 500"},
				{TestName: "times out", File: "/home/dev/shop/test/math.test.js", Line: 23, Message: "test timed out after 50ms"},
			},
		}, ParseRunOutcome("node --test --test-reporter=tap", "", readFixture(t, "nodetest-tap.txt")))
	})
}

// nodetest-both.txt is a real log with the spec and TAP reporters both writing
// to stdout, their lines interleaved. Each failure is reported once.
func TestNodeTest_BothReportersInterleaved(t *testing.T) {
	o := ParseRunOutcome("npm test", "", readFixture(t, "nodetest-both.txt"))

	require.NotNil(t, o.Summary)
	assert.Equal(t, TestSummary{Passed: 2, Failed: 9}, *o.Summary)

	names := make([]string, 0, len(o.Failures))
	for _, failure := range o.Failures {
		names = append(names, failure.TestName)
	}
	assert.Equal(t, []string{
		"helper", "deep # hash", "string", "cause", "db > reads", "db", "a > same", "b > same", "own error > sub",
	}, names)
}

const nodeSpecRun = `▶ cart
  ✖ pays (1.5ms)
✖ cart (2.1ms)
ℹ tests 1
ℹ suites 1
ℹ pass 0
ℹ fail 1
ℹ cancelled 0
ℹ skipped 0
ℹ todo 0
ℹ duration_ms 41.8

✖ failing tests:

test at test/cart.test.js:4:3
✖ pays (1.5ms)
  Error: declined
      at TestContext.<anonymous> (file:///home/dev/shop/test/cart.test.js:5:9)
`

// nodeTotals builds a spec reporter's closing totals.
func nodeTotals(pass, skipped string) string {
	return "ℹ tests 9\nℹ suites 0\nℹ pass " + pass + "\nℹ fail 0\nℹ cancelled 0\nℹ skipped " + skipped +
		"\nℹ todo 0\nℹ duration_ms 41.8\n"
}

// nodeTAPTotals builds the closing totals of a TAP run without skipped tests.
func nodeTAPTotals(pass string) string {
	return strings.ReplaceAll(nodeTotals(pass, "0"), "ℹ", "#")
}

func TestNodeTest_Outcome(t *testing.T) {
	const filtered = "node --test --test-name-pattern=typo"
	paysFailure := output.TestFailure{
		TestName: "cart > pays", File: "test/cart.test.js", Line: 5, Message: "Error: declined",
	}
	noTests := Outcome{Summary: &TestSummary{NoTests: true}, NoTests: true}

	tests := []struct {
		name    string
		command string
		log     string
		want    Outcome
	}{
		{
			name:    "es module stack trace",
			command: "node --test",
			log:     nodeSpecRun,
			want:    Outcome{Summary: &TestSummary{Failed: 1}, Failures: []output.TestFailure{paysFailure}},
		},
		{
			name:    "killed before the totals",
			command: "node --test",
			log:     "✔ adds (0.3ms)\n▶ cart\n  ✖ pays (1.5ms)\n",
			want:    Outcome{},
		},
		{
			name:    "killed in the middle of the totals",
			command: "node --test",
			log:     "✔ adds (0.3ms)\nℹ tests 1\nℹ suites 0\nℹ pass 1\n",
			want:    Outcome{},
		},
		{
			name:    "a parent that failed only through its child isn't listed",
			command: "node --test",
			log:     nodeSpecRun + "\ntest at test/cart.test.js:3:1\n✖ cart (2.1ms)\n  '1 subtest failed'\n",
			want:    Outcome{Summary: &TestSummary{Failed: 1}, Failures: []output.TestFailure{paysFailure}},
		},
		{
			// Node 22 and older mark it "✖", newer ones "⚠".
			name:    "a failed todo test isn't listed",
			command: "node --test",
			log:     nodeSpecRun + "\ntest at test/cart.test.js:9:1\n✖ refunds (0.8ms) # TODO\n  Error: not yet\n",
			want:    Outcome{Summary: &TestSummary{Failed: 1}, Failures: []output.TestFailure{paysFailure}},
		},
		{
			name:    "a passing run doesn't hide the failure of the one before it",
			command: "npm test --workspaces",
			log:     nodeSpecRun + "✔ adds (0.3ms)\n" + nodeTotals("9", "0"),
			want:    Outcome{Summary: &TestSummary{Passed: 9, Failed: 1}, Failures: []output.TestFailure{paysFailure}},
		},
		{
			name:    "a second failing run keeps its nested names",
			command: "node --test a; node --test b",
			log:     nodeSpecRun + "✔ adds (0.3ms)\n" + strings.ReplaceAll(nodeSpecRun, "1.5ms", "1.7ms"),
			want:    Outcome{Summary: &TestSummary{Failed: 2}, Failures: []output.TestFailure{paysFailure, paysFailure}},
		},
		{
			// Node says "fail 0" here and exits 1.
			name:    "a suite whose hook threw is an error",
			command: "node --test",
			log: "▶ db\n  ✔ connects (0.2ms)\n✖ db (0.7ms)\n" + nodeTotals("1", "0") +
				"\n✖ failing tests:\n\ntest at test/db.test.js:3:1\n✖ db (0.7ms)\n  Error: connection still open\n" +
				"      at SuiteContext.<anonymous> (/home/dev/shop/test/db.test.js:5:11)\n",
			want: Outcome{
				Summary: &TestSummary{Passed: 1, Errors: 1},
				Failures: []output.TestFailure{{
					TestName: "db", File: "test/db.test.js", Line: 5, Message: "Error: connection still open",
				}},
			},
		},
		{
			name:    "a suite whose hook threw is an error, tap",
			command: "node --test",
			log: "TAP version 13\n# Subtest: db\n    # Subtest: connects\n    ok 1 - connects\n    1..1\nnot ok 1 - db\n" +
				"  ---\n  type: 'suite'\n  location: '/home/dev/shop/test/db.test.js:3:1'\n  failureType: 'hookFailed'\n" +
				"  error: 'connection still open'\n  ...\n1..1\n" + nodeTAPTotals("1"),
			want: Outcome{
				Summary: &TestSummary{Passed: 1, Errors: 1},
				Failures: []output.TestFailure{{
					TestName: "db", File: "/home/dev/shop/test/db.test.js", Line: 3, Message: "connection still open",
				}},
			},
		},
		{
			name:    "no test files",
			command: "node --test",
			log:     nodeTotals("0", "0"),
			want:    noTests,
		},
		{
			name:    "name filter matched nothing: files reported as passing tests",
			command: filtered,
			log:     "✔ test/cart.test.js (41.1ms)\n" + nodeTotals("1", "0"),
			want:    noTests,
		},
		{
			name:    "name filter matched nothing, tap",
			command: filtered,
			log: "TAP version 13\n# Subtest: test/cart.test.js\nok 1 - test/cart.test.js\n" +
				nodeTAPTotals("1"),
			want: noTests,
		},
		{
			name:    "name filter matched nothing: every test skipped",
			command: filtered,
			log:     "﹣ adds (0.3ms) # test name does not match pattern\n" + nodeTotals("0", "9"),
			want:    Outcome{Summary: &TestSummary{Skipped: 9, NoTests: true}, NoTests: true},
		},
		{
			name:    "name filter matched in one of three files",
			command: filtered,
			log:     "✔ test/cart.test.js (41.1ms)\n▶ money\n  ✔ adds (0.3ms)\n✔ money (0.9ms)\n✔ test/tax.test.js (40.2ms)\n" + nodeTotals("3", "0"),
			want:    Outcome{Summary: &TestSummary{Passed: 1}},
		},
		{
			name:    "name filter matched in one of two files, tap",
			command: filtered,
			log: "TAP version 13\n# Subtest: adds\nok 1 - adds\n# Subtest: test/cart.test.js\nok 2 - test/cart.test.js\n" +
				nodeTAPTotals("2"),
			want: Outcome{Summary: &TestSummary{Passed: 1}},
		},
		{
			name:    "both reporters list the same files",
			command: filtered,
			log: "✔ adds (0.3ms)\n✔ test/cart.test.js (41.1ms)\n" + nodeTotals("2", "0") +
				"TAP version 13\nok 1 - adds\nok 2 - test/cart.test.js\n" + nodeTAPTotals("2"),
			want: Outcome{Summary: &TestSummary{Passed: 1}},
		},
		{
			// Node 18 and 20 skip the tests, and name the file when it's a
			// script without test().
			name:    "name filter matched nothing: tests skipped, a script passed",
			command: filtered,
			log:     "﹣ adds (0.3ms) # test name does not match pattern\n✔ /home/dev/shop/test/smoke.js (35.4ms)\n" + nodeTotals("1", "1"),
			want:    Outcome{Summary: &TestSummary{Skipped: 1, NoTests: true}, NoTests: true},
		},
		{
			name:    "a filtered test fails while other files have no match",
			command: "npm test -- '--test-name-pattern=pays'",
			log:     strings.Replace(nodeSpecRun, "ℹ pass 0", "ℹ pass 2", 1) + "✔ test/a.test.js (41.1ms)\n✔ test/b.test.js (41.1ms)\n",
			want:    Outcome{Summary: &TestSummary{Failed: 1}, Failures: []output.TestFailure{paysFailure}},
		},
		{
			name:    "a skip pattern left nothing to run",
			command: "npm test -- '--test-skip-pattern=.*'",
			log:     "✔ test/cart.test.js (41.1ms)\n✔ test/tax.test.js (40.2ms)\n" + nodeTotals("2", "0"),
			want:    noTests,
		},
		{
			name:    "a package script runs only marked tests and there are none",
			command: "npm run test:only",
			log:     "\n> shop@1.0.0 test:only\n> node --test --test-only\n\n✔ test/cart.test.js (41.1ms)\n" + nodeTotals("1", "0"),
			want:    noTests,
		},
		{
			name:    "a script without test() counts as the test node says it is",
			command: "node --test",
			log:     "✔ test/smoke.js (41.1ms)\n" + nodeTotals("1", "0"),
			want:    Outcome{Summary: &TestSummary{Passed: 1}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseRunOutcome(tt.command, "", []byte(tt.log)))
		})
	}
}
