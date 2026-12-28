package formatters

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each case is a filtered run in which one top-level test passed. Whether it
// counts depends on its name: node prints a file without a selected test the
// same way as a test.
func TestNodeTest_FilesAreNotTests(t *testing.T) {
	const filter = "node --test --test-name-pattern=x "
	project := t.TempDir()
	for _, file := range []string{"user login.test.js", "web/user logout.test.js", "node_modules/a/bad login.test.js"} {
		require.NoError(t, os.MkdirAll(filepath.Join(project, filepath.Dir(file)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(project, file), nil, 0o644))
	}

	tests := []struct {
		name    string
		command string
		printed string // a script line in the log
		passed  string
		isFile  bool
	}{
		// What node runs when it's given no files.
		{name: "default: .test", command: filter, passed: "cart.test.js", isFile: true},
		{name: "default: -test", command: filter, passed: "src/cart-test.mjs", isFile: true},
		{name: "default: _test", command: filter, passed: "src/cart_test.cts", isFile: true},
		{name: "default: test-", command: filter, passed: "test-cart.js", isFile: true},
		{name: "default: test.js", command: filter, passed: "src/test.js", isFile: true},
		{name: "default: any script in test/", command: filter, passed: "pkg/test/unit/cart.js", isFile: true},
		{name: "default: a space in the file name", command: filter, passed: "test/my cart.test.js", isFile: true},
		{name: "spec file from a script the log doesn't show", command: "npm test -- --test-name-pattern=x", passed: "src/cart.spec.js", isFile: true},

		{name: "default: a space in the name of a file at the root", command: filter, passed: "user login.test.js", isFile: true},
		{name: "default: the same after cd", command: "cd web && " + filter, passed: "user logout.test.js", isFile: true},

		// Files, directories and globs in the command.
		{name: "file without an extension", command: filter + "check", passed: "check", isFile: true},
		{name: "file with ./", command: filter + "./scripts/check.js", passed: "scripts/check.js", isFile: true},
		{name: "file above the directory", command: "cd pkg && " + filter + "../check", passed: "../check", isFile: true},
		{name: "quoted file with a space", command: filter + "'my check.js'", passed: "my check.js", isFile: true},
		{name: "absolute path of a given file", command: filter + "scripts/check", passed: "/home/dev/shop/scripts/check", isFile: true},
		{name: "script in a given directory", command: filter + "checks/", passed: "/home/dev/shop/checks/unit/a.js", isFile: true},
		{name: "glob", command: filter + "'src/**/*.check.js'", passed: "src/a/b.check.js", isFile: true},
		{name: "glob, nothing for the stars", command: filter + "'**/*.check.js'", passed: "a.check.js", isFile: true},
		{name: "glob with braces", command: filter + "'src/*.{check,it}.js'", passed: "src/a.it.js", isFile: true},
		{name: "file passed on to a package script", command: "npm test -- '--test-name-pattern=x' 'check'", passed: "check", isFile: true},
		{name: "file in a script npm printed", command: "npm run smoke", printed: "> " + filter + "check", passed: "check", isFile: true},
		{name: "file in a script bun printed", command: "bun run smoke", printed: "$ " + filter + "check", passed: "check", isFile: true},

		// Tests whose titles look like files.
		{name: "title ends in a file name", command: filter, passed: "loads config.js"},
		{name: "title ends in a test file name", command: filter, passed: "loads cart.test.js"},
		{name: "title matches only a dependency's file", command: filter, passed: "bad login.test.js"},
		{name: "title ends in a path", command: filter, passed: "loads test/config.js"},
		{name: "title is a fixture's path", command: filter + "test/fixtures.test.js", passed: "fixtures/a.js"},
		{name: "title is a file name", command: filter, passed: "config.js"},
		{name: "title is the value of the filter", command: "node --test --test-name-pattern config.js", passed: "config.js"},
		{name: "title is a word of the command", command: "npm run check -- --test-name-pattern=check", passed: "check"},
		{name: "title matches a glob for files at the root", command: filter + "'*.js'", passed: "loads config.js"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := Outcome{Summary: &TestSummary{Passed: 1}}
			if tt.isFile {
				want = Outcome{Summary: &TestSummary{NoTests: true}, NoTests: true}
			}
			spec := tt.printed + "\n✔ " + tt.passed + " (0.3ms)\n" + nodeTotals("1", "0")
			assert.Equal(t, want, ParseRunOutcome(tt.command, project, []byte(spec)), "spec reporter")

			tap := tt.printed + "\nTAP version 13\n# Subtest: " + tt.passed + "\nok 1 - " + tt.passed + "\n" + nodeTAPTotals("1")
			assert.Equal(t, want, ParseRunOutcome(tt.command, project, []byte(tap)), "tap reporter")
		})
	}
}
