package formatters

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHasIntentionalZeroFlag guards against substring matching. "--co" is a
// prefix of "--cov", "--color", "--config", and
// "--continue-on-collection-errors", so a strings.Contains check silently
// disabled no-tests detection for `pytest --cov=app -k typo` and most other
// real CI commands - the feature was off exactly where it mattered most.
func TestHasIntentionalZeroFlag(t *testing.T) {
	tests := []struct {
		name    string
		command string
		want    bool
	}{
		{"plain pytest", "pytest -k typo", false},
		{"collect-only", "pytest --collect-only tests/", true},
		{"co abbreviation", "pytest --co tests/", true},
		{"fixtures", "pytest --fixtures", true},
		{"markers", "pytest --markers", true},
		{"passWithNoTests", "jest --passWithNoTests", false},
		{"listTests", "jest --listTests", true},

		// Flags that merely start with an opt-out flag's name.
		{"coverage flag", "pytest --cov=app -k typo", false},
		{"cov-report", "pytest --cov-report=xml tests/", false},
		{"color flag", "pytest --color=yes -k typo", false},
		{"config flag", "pytest --config=setup.cfg -k typo", false},
		{"count flag", "pytest --count=3 tests/", false},
		{"continue-on-collection-errors", "pytest --continue-on-collection-errors", false},
		{"vitest coverage", "vitest run --coverage", false},

		{"flag with = value still matches", "pytest --collect-only=x tests/", true},
		{"case insensitive", "jest --LISTTESTS", true},
		{"quoted", "pytest '--collect-only' tests/", true},
		{"flag name inside a path is not a flag", "pytest tests/--collect-only-fixture", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, hasIntentionalZeroFlag(tt.command))
		})
	}
}

// readFixture returns a real runner log from testdata.
func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	log, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return log
}

// The framework is recognized from its output when the command is a wrapper,
// and a command or a log that mentions another framework doesn't change it.
func TestDetectFormatter(t *testing.T) {
	const (
		bunLog        = "bun test v1.4.2 (744846f84)\n\n 1 pass\n 0 fail\nRan 1 test across 1 file. [8.00ms]\n"
		nodeLog       = "✔ adds (0.3ms)\nℹ tests 1\nℹ suites 0\nℹ pass 1\nℹ fail 0\nℹ duration_ms 41.8\n"
		nodeTAPLog    = "TAP version 13\n# Subtest: adds\nok 1 - adds\n  ---\n  duration_ms: 0.3\n  ...\n"
		playwrightLog = "\nRunning 1 test using 1 worker\n\n  ✓  1 tests/a.spec.ts:3:1 › adds (2ms)\n\n  1 passed (297ms)\n"
		vitestLog     = " Test Files  1 passed (1)\n      Tests  1 passed (1)\n"
		jestLog       = "PASS src/a.test.ts\nTests:       1 passed, 1 total\n"
		goLog         = "ok  \tgithub.com/example/a\t0.002s\n"
		goVerboseLog  = "=== RUN   TestRun\n" + bunLog + "--- PASS: TestRun (0.00s)\n"
		pytestLog     = "===== test session starts =====\ncollected 1 item\n\n===== 1 passed in 0.10s =====\n"
	)

	tests := []struct {
		name    string
		command string
		log     string
		want    string
	}{
		{"npm test running bun", "npm test", bunLog, "buntest"},
		{"npm test running node", "npm test", nodeLog, "nodetest"},
		{"npm test running node with tap", "npm test", nodeTAPLog, "nodetest"},
		{"make running playwright", "make test", playwrightLog, "playwright"},
		{"bun run test running vitest", "bun run test", vitestLog, "jest"},
		{"bun run test running playwright", "bun run test", playwrightLog, "playwright"},
		{"bun run test running bun", "bun run test", bunLog, "buntest"},

		{"bun test without output", "bun --silent test src", "", "buntest"},
		{"bun test in a shell", `bash -c 'bun test "$@"' rr a.test.ts`, "", "buntest"},
		{"bunx playwright test without output", "bunx playwright test", "", "playwright"},
		{"node with flags before --test", "node --import tsx --test src", "", "nodetest"},
		{"bun run test without output", "bun run test", "", ""},
		{"a script named like bun test", "bun run test:unit", "", ""},
		{"node running a script before another tool's --test", "node build.js && tool --test", "", ""},
		{"installing playwright", "npx playwright install", "", ""},

		{"bun test of a file named after jest", "bun test tests/jest-compat.test.ts", bunLog, "buntest"},
		{"wrapper given a file named after pytest", "npm test tests/pytest-docs.spec.ts", playwrightLog, "playwright"},
		{"node tests that talk about collected items", "npm test", "✔ keeps collected items (0.3ms)\n" + nodeLog, "nodetest"},

		{"vitest suite that runs bun", "bun run test", bunLog + vitestLog, "jest"},
		{"jest suite that runs playwright", "npm test", playwrightLog + jestLog, "jest"},
		{"go suite that prints bun output", "make test", goVerboseLog + goLog, "gotest"},
		{"pytest suite that runs node", "make test", nodeLog + pytestLog, "pytest"},
		{"bun suite that runs vitest", "npm test", "bun test v1.4.2 (744846f84)\n" + vitestLog + bunLog, "buntest"},
		{"playwright after bun in a chain", "npm run check", bunLog + playwrightLog, "playwright"},
		{"bun after playwright in a chain", "npm run check", playwrightLog + bunLog, "buntest"},
		{"playwright after vitest in a chain", "bunx vitest run && bunx playwright test", vitestLog + playwrightLog, "playwright"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ""
			if formatter := detectFormatter(tt.command, []byte(tt.log)); formatter != nil {
				got = formatter.Name()
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
