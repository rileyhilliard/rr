package hook

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"mvdan.cc/sh/v3/shell"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/exec"
)

// monorepo is the project most tests use. 'unit' covers the whole repository
// and 'api' one directory of it.
const monorepo = `
version: 1
tasks:
  unit:
    run: npx vitest run {args}
    replaces: [vitest run, npm test, node --test, yarn check-all]
  api:
    run: cd apps/api && npx jest {args}
    replaces: [{command: jest, in: apps/api}, {command: npm test, in: apps/api}]
`

// newProject writes a project with this .rr.yaml and these files, and returns
// its root.
func newProject(t *testing.T, rrYAML string, files ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, file := range files {
		path := filepath.Join(root, file)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, nil, 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, config.ConfigFileName), []byte(rrYAML), 0o600))
	return root
}

func newMonorepo(t *testing.T) string {
	t.Helper()
	return newProject(t, monorepo,
		"src/a.test.ts", "src/with space.test.ts", "e2e/login/login.spec.ts",
		"apps/web/src/b.test.ts", "apps/web/login/x.ts", "apps/web/vitest.config.ts", "apps/web/app/[id]/page.test.ts",
		"apps/api/src/c.test.ts", "apps/api/test_d.py")
}

// loadProject finds and loads the .rr.yaml above dir.
func loadProject(dir string) (*Project, error) {
	for ; ; dir = filepath.Dir(dir) {
		path := filepath.Join(dir, config.ConfigFileName)
		if _, err := os.Stat(path); err == nil {
			cfg, err := config.Load(path)
			if err != nil {
				return nil, err
			}
			if err := config.Validate(cfg); err != nil {
				return nil, err
			}
			return &Project{Root: dir, Config: cfg}, nil
		}
		if dir == filepath.Dir(dir) {
			return nil, nil
		}
	}
}

func shellPayload(t *testing.T, command any, dir string) []byte {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"tool_name":  "Bash",
		"tool_input": map[string]any{"command": command},
		"cwd":        dir,
	})
	require.NoError(t, err)
	return payload
}

func decide(payload []byte, dir string, env map[string]string) Decision {
	return Decide(Input{
		Payload:     payload,
		Dir:         dir,
		Getenv:      func(name string) string { return env[name] },
		LoadProject: loadProject,
	})
}

// suggested is the command line in a refusal.
func suggested(t *testing.T, d Decision) string {
	t.Helper()
	require.NotEmpty(t, d.Refusal, "the command was let through (note: %q)", d.Note)
	assert.Empty(t, d.Note)
	_, rest, found := strings.Cut(d.Refusal, ":\n  ")
	require.True(t, found, "no command in %q", d.Refusal)
	line, _, _ := strings.Cut(rest, "\n")
	return line
}

// rrWords are the words rr gets when a shell runs the suggested command.
func rrWords(t *testing.T, d Decision) []string {
	t.Helper()
	words, err := shell.Split(suggested(t, d))
	require.NoError(t, err)
	return words
}

// commandOnHost is what the suggested command makes the task run.
func commandOnHost(t *testing.T, root string, d Decision) string {
	t.Helper()
	words := rrWords(t, d)
	project, err := loadProject(root)
	require.NoError(t, err)
	task, args := project.Config.Tasks[words[1]], words[2:]
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	run, err := exec.ApplyTaskArgs(task.SingleRun(), args)
	require.NoError(t, err)
	return run
}

func TestDecide_MessageNamesTheCommandTheTaskAndTheWayOut(t *testing.T) {
	root := newProject(t, `
version: 1
tasks:
  test: {run: "npx vitest run {args}", replaces: [vitest run]}
`, "apps/web/src/a.test.ts")

	got := decide(shellPayload(t, `cd apps/web && bunx vitest run src/a.test.ts -t "adds one" | tail -20`, root), "", nil)

	assert.Equal(t, Decision{Refusal: `Run this through rr so it uses the shared test machines:
  rr test -- apps/web/src/a.test.ts -t 'adds one'
That replaces only 'vitest run'. Keep the rest of your command line around it.
The 'test' task replaces 'vitest run' here (.rr.yaml). To run it on this machine anyway, put RR_LOCAL=1 in front.`}, got)
}

func TestDecide_FindsTestCommandsWhereverTheyRun(t *testing.T) {
	root := newMonorepo(t)
	tests := []struct {
		name    string
		command string
		want    []string
	}{
		{"alone", "vitest run", []string{"rr", "unit"}},
		{"after other commands", "git status && ls; vitest run src/a.test.ts 2>&1 | tail -20", []string{"rr", "unit", "src/a.test.ts"}},
		{"in the background", "vitest run > log &", []string{"rr", "unit"}},
		{"in a subshell", "(cd src && vitest run a.test.ts)", []string{"rr", "unit", "src/a.test.ts"}},
		{"in a loop", "for i in 1 2 3; do vitest run src/a.test.ts; done", []string{"rr", "unit", "src/a.test.ts"}},
		{"in a condition", "if vitest run src; then echo ok; fi", []string{"rr", "unit", "src"}},
		{"in an else branch", "if [ -f x ]; then cd /; else vitest run src; fi", []string{"rr", "unit", "src"}},
		{"in a case", "case $x in a) vitest run src;; esac", []string{"rr", "unit", "src"}},
		{"in a function", "t() { vitest run src; }; t", []string{"rr", "unit", "src"}},
		{"in a substitution", `echo "result: $(vitest run src)"`, []string{"rr", "unit", "src"}},
		{"in a substitution in an assignment", "OUT=$(vitest run src)", []string{"rr", "unit", "src"}},
		{"in a process substitution", "diff <(vitest run src) expected", []string{"rr", "unit", "src"}},
		{"in a login shell", `bash -lc 'cd apps && cd .. && vitest run src'`, []string{"rr", "unit", "src"}},
		{"in a shell with combined options", `bash -euo pipefail -c "vitest run src"`, []string{"rr", "unit", "src"}},
		{"in a shell in a shell", `zsh -c "sh -c 'vitest run src'"`, []string{"rr", "unit", "src"}},
		{"in shell text with a variable", `bash -c "echo $HOME; vitest run src"`, []string{"rr", "unit", "src"}},
		{"after a cd that may fail", "cd src || exit 1; vitest run a.test.ts", []string{"rr", "unit", "src/a.test.ts"}},
		{"on several lines", "set -e\n# run the tests\nvitest \\\n  run src", []string{"rr", "unit", "src"}},
		{"after a cd in a pipe", "cd src | cat; vitest run src", []string{"rr", "unit", "src"}},
		{"after an unknown directory and a known one", "cd $X; cd " + root + "; vitest run src", []string{"rr", "unit", "src"}},

		{"behind assignments", "NODE_ENV=test vitest run src", []string{"rr", "unit", "src"}},
		{"behind env", "env -u FOO NODE_ENV=test vitest run src", []string{"rr", "unit", "src"}},
		{"behind the time keyword", "time vitest run src", []string{"rr", "unit", "src"}},
		{"behind the time program", "/usr/bin/time -l vitest run src", []string{"rr", "unit", "src"}},
		{"behind timeout with options", "timeout -k 5 --signal=KILL 900 vitest run src", []string{"rr", "unit", "src"}},
		{"behind nohup, nice and caffeinate", "nohup nice -n 10 caffeinate -t 60 vitest run src", []string{"rr", "unit", "src"}},
		{"behind exec and command", "command exec vitest run src", []string{"rr", "unit", "src"}},
		{"behind npx with a package", "npx --yes -p vitest vitest run src", []string{"rr", "unit", "src"}},
		{"behind bunx", "bunx --bun vitest run src", []string{"rr", "unit", "src"}},
		{"behind bun x", "bun x vitest run src", []string{"rr", "unit", "src"}},
		{"behind pnpm exec", "pnpm exec vitest run src", []string{"rr", "unit", "src"}},
		{"behind pnpm dlx", "pnpm dlx vitest run src", []string{"rr", "unit", "src"}},
		{"behind pnpm", "pnpm vitest run src", []string{"rr", "unit", "src"}},
		{"behind yarn", "yarn vitest run src", []string{"rr", "unit", "src"}},
		{"by path", "./node_modules/.bin/vitest run src", []string{"rr", "unit", "src"}},
		{"with a quoted program", `"vitest" 'run' src`, []string{"rr", "unit", "src"}},
		{"an entry that names its runner", "yarn check-all src", []string{"rr", "unit", "src"}},
		{"a program with an option in the entry", "node --test src/a.test.ts", []string{"rr", "unit", "src/a.test.ts"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, rrWords(t, decide(shellPayload(t, tt.command, root), "", nil)))
		})
	}
}

func TestDecide_LetsOtherCommandsRun(t *testing.T) {
	root := newMonorepo(t)
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "x.test.ts"), nil, 0o600))
	tests := []struct{ name, command string }{
		{"a search for the command", "grep -rn vitest src"},
		{"a search for all of it", `grep -rn "vitest run" .`},
		{"a commit message", `git commit -m "run vitest run"`},
		{"a commit message with the command on its own line", "git commit -m \"Fix\n\nvitest run\n\""},
		{"printed text", `echo "vitest run"`},
		{"unquoted printed text", "echo vitest run"},
		{"a comment", "ls # vitest run"},
		{"a here-document", "cat > notes.md <<'EOF'\nvitest run\nEOF"},
		{"an rr task", "rr unit"},
		{"an rr run", `rr run "vitest run"`},
		{"an rr run in words", "rr run vitest run"},
		{"an rr task behind a timeout", "timeout 600 rr unit -- vitest run"},
		{"another machine", "ssh box vitest run"},
		{"another machine with quotes", `ssh box "cd app && vitest run"`},
		{"a container", "docker run image vitest run"},
		{"a package install", "npm install vitest"},
		{"a different subcommand", "vitest list"},
		{"a longer word", "vitest running"},
		{"a script of another name", "npm run test:watch"},
		{"a lookup of the program", "command -v vitest run"},
		{"a program only the shell knows", "$RUNNER run"},
		{"only an entry's last word", "check-all"},
		{"help", "vitest run --help"},
		{"short help", "npx vitest run -h"},
		{"a version", "vitest run --version"},
		{"a short version", "vitest run -v"},
		{"a listing", "npm test -- --listTests"},
		{"a snapshot update", "npx vitest run -u"},
		{"a snapshot update of one kind", "npx vitest run --update=new src/a.test.ts"},
		{"a script's snapshot update", "npm test -- --updateSnapshot"},
		{"a test runner's window", "npx vitest run --ui"},
		{"watch mode", "npx vitest run --watch src/a.test.ts"},
		{"an entry of another directory", "jest"},
		{"a path in another directory than the entry's", "jest apps/web/src/b.test.ts"},
		{"paths in and out of the entry's directory", "jest apps/api/src/c.test.ts src/a.test.ts"},
		{"a directory only the shell knows", `cd "$OTHER" && vitest run`},
		{"the previous directory", "cd - && vitest run"},
		{"a relative directory in an unknown one", "cd $X; cd src; vitest run"},
		{"a directory that depends on a branch", "if [ -d x ]; then cd x; fi; vitest run"},
		{"a directory from popd", "popd; vitest run"},
		{"a directory env picks", "env -C /elsewhere vitest run"},
		{"another package's script", "npm test --workspace=apps/web"},
		{"another package npx picks", "npx -w apps/web vitest run src/b.test.ts"},
		{"every package through npx", "npx --workspaces vitest run"},
		{"another package pnpm picks", "pnpm --filter web vitest run"},
		{"every package", "pnpm -r vitest run"},
		{"another project", "cd / && vitest run"},
		{"a file outside the project", "vitest run " + filepath.Join(outside, "x.test.ts")},
		{"a config outside the project", "vitest run --config " + filepath.Join(outside, "x.test.ts")},
		{"a config outside the project, after =", "vitest run --config=" + filepath.Join(outside, "x.test.ts")},
		{"an empty command", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, Decision{}, decide(shellPayload(t, tt.command, root), "", nil))
		})
	}
}

func TestDecide_ArgumentsStillMeanTheSame(t *testing.T) {
	root := newMonorepo(t)
	tests := []struct {
		name    string
		dir     string // the session's, in the project
		command string
		want    []string
	}{
		{"a filter with shell characters", "", `vitest run -t "it's \$5 | a"`, []string{"rr", "unit", "--", "-t", "it's $5 | a"}},
		{"an empty argument", "", `vitest run -t ""`, []string{"rr", "unit", "--", "-t", ""}},
		{"a path with a space", "", `vitest run src/with\ space.test.ts`, []string{"rr", "unit", "src/with space.test.ts"}},
		{"a path typed with a dot", "", "vitest run ./src", []string{"rr", "unit", "./src"}},
		{"an absolute path", "", "vitest run " + root + "/src/a.test.ts", []string{"rr", "unit", "./src/a.test.ts"}},
		{"a path from a subdirectory", "apps/web", "vitest run src/b.test.ts", []string{"rr", "unit", "apps/web/src/b.test.ts"}},
		{"a dotted path from a subdirectory", "apps/web", "vitest run ./src/", []string{"rr", "unit", "./apps/web/src/"}},
		{"a path above a subdirectory", "apps/web", "vitest run ../../src", []string{"rr", "unit", "./src"}},
		{"a line in a file", "apps/web", "vitest run src/b.test.ts:12", []string{"rr", "unit", "apps/web/src/b.test.ts:12"}},
		{"a test in a file", "apps/api", "vitest run test_d.py::TestD::test_x", []string{"rr", "unit", "apps/api/test_d.py::TestD::test_x"}},
		{"everything below a directory", "apps/web", "vitest run ./...", []string{"rr", "unit", "./apps/web/..."}},
		{"a path in an option", "apps/web", "vitest run --config=vitest.config.ts", []string{"rr", "unit", "--", "--config=apps/web/vitest.config.ts"}},
		{"a path after an option", "apps/web", "vitest run --config vitest.config.ts src", []string{"rr", "unit", "--", "--config", "apps/web/vitest.config.ts", "apps/web/src"}},
		{"an option's path outside the project", "apps/web", "vitest run --outputFile /dev/null src", []string{"rr", "unit", "--", "--outputFile", "/dev/null", "apps/web/src"}},
		{"a filter named like a directory", "apps/web", "vitest run src -t login", []string{"rr", "unit", "--", "apps/web/src", "-t", "login"}},
		{"a build tag named like a directory", "apps/web", "vitest run -tags login ./...", []string{"rr", "unit", "--", "-tags", "login", "./apps/web/..."}},
		{"a build tag in one word", "apps/web", "vitest run -tags=login", []string{"rr", "unit", "--", "-tags=login"}},
		{"watch mode turned off", "", "vitest run --watch=false", []string{"rr", "unit", "--", "--watch=false"}},
		{"a word that isn't a path", "apps/web", "vitest run src capacity", []string{"rr", "unit", "apps/web/src", "capacity"}},
		{"a file with brackets in its name", "apps/web", "vitest run app/[id]/page.test.ts", []string{"rr", "unit", "apps/web/app/[id]/page.test.ts"}},

		{"the directory of the entry", "apps/api", "jest src/c.test.ts", []string{"rr", "api", "src/c.test.ts"}},
		{"below the directory of the entry", "apps/api/src", "jest c.test.ts", []string{"rr", "api", "src/c.test.ts"}},
		{"a path into the directory of the entry", "", "jest apps/api/src/c.test.ts", []string{"rr", "api", "src/c.test.ts"}},
		{"a path out of the directory of the entry", "apps/api", "jest ../web/src/b.test.ts", []string{"rr", "api", "../web/src/b.test.ts"}},
		{"the closest entry of two", "apps/api", "npm test -- src/c.test.ts", []string{"rr", "api", "src/c.test.ts"}},
		{"the entry around the command before one a path is in", "", "npm test -- apps/api/src/c.test.ts", []string{"rr", "unit", "apps/api/src/c.test.ts"}},
		{"a script's options", "", "npm test --silent -- -t adds", []string{"rr", "unit", "--", "-t", "adds"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := decide(shellPayload(t, tt.command, filepath.Join(root, tt.dir)), "", nil)
			assert.Equal(t, tt.want, rrWords(t, got))
		})
	}
}

func TestDecide_UnresolvedArgumentsAreShownAsTyped(t *testing.T) {
	root := newMonorepo(t)
	tests := []struct {
		name, dir, command, want, note string
	}{
		{name: "a glob", command: "vitest run src/*.test.ts", want: "rr unit src/*.test.ts"},
		{name: "a variable", command: `for f in a b; do vitest run "$f"; done`, want: `rr unit "$f"`},
		{name: "a glob from another directory", dir: "apps/web", command: "vitest run src/*.test.ts",
			want: "rr unit src/*.test.ts",
			note: "src/*.test.ts is as you typed it. If it's a path, make it relative to the project root."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := decide(shellPayload(t, tt.command, filepath.Join(root, tt.dir)), "", nil)
			assert.Equal(t, tt.want, suggested(t, got))
			assert.Equal(t, tt.note, extraLines(got))
		})
	}
}

// extraLines are the lines between the suggested command and the last line.
func extraLines(d Decision) string {
	lines := strings.Split(d.Refusal, "\n")
	return strings.Join(lines[2:len(lines)-1], "\n")
}

func TestDecide_LongestEntryWins(t *testing.T) {
	root := newProject(t, `
version: 1
tasks:
  all: {run: "npm run all -- {args}", replaces: [playwright, npx playwright test]}
  e2e: {run: "npx playwright test {args}", replaces: [playwright test]}
  web: {run: "npx playwright test {args}", replaces: [{command: playwright, in: web}]}
`, "web/x.ts")

	tests := []struct{ command, wantTask string }{
		{"playwright test", "e2e"},
		{"bunx playwright test", "e2e"},
		{"npx playwright test", "all"},
		{"cd web && playwright test", "e2e"},
		{"cd web && playwright", "web"},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			assert.Equal(t, tt.wantTask, rrWords(t, decide(shellPayload(t, tt.command, root), "", nil))[1])
		})
	}
}

func TestDecide_TheTaskRunsWhatWasAsked(t *testing.T) {
	tests := []struct {
		name, run, replaces, command string
		want                         string
	}{
		{"words the task already has", "npx vitest run {args}", "vitest", "vitest run a.test.ts",
			"npx vitest run 'a.test.ts'"},
		{"words a compound task already has", "cd web && npx vitest run {args} | cat", "vitest", "vitest run a.test.ts",
			"cd web && npx vitest run 'a.test.ts' | cat"},
		{"options the task already has", "go test -race {args:-./...}", "go test", "go test -race ./pkg",
			"go test -race './pkg'"},
		{"a default isn't a word the task has", "go test {args:-./...}", "go test", "go test ./... -run X",
			"go test './...' '-run' 'X'"},
		{"verbose is not a version", "go test {args:-./...}", "go test", "go test -v ./pkg",
			"go test '-v' './pkg'"},
		{"a package manager's separator", "npx vitest run {args}", "npm test", "npm test -- -t adds",
			"npx vitest run '-t' 'adds'"},
		{"a task that needs the separator", "npm test", "npm test", "npm test -- -t adds",
			"npm test '--' '-t' 'adds'"},
		{"a task with a separator of its own", "npm test -- {args}", "npm test", "npm test -- -t adds",
			"npm test -- '-t' 'adds'"},
		{"another package manager than the task's", "npm test", "yarn test", "yarn test -t adds",
			"npm test '--' '-t' 'adds'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rrYAML, err := json.Marshal(map[string]any{"version": 1, "tasks": map[string]any{
				"check": map[string]any{"run": tt.run, "replaces": []string{tt.replaces}},
			}})
			require.NoError(t, err)
			root := newProject(t, string(rrYAML), "pkg/x.go")

			got := decide(shellPayload(t, tt.command, root), "", nil)

			assert.Equal(t, tt.want, commandOnHost(t, root, got))
		})
	}
}

func TestDecide_SaysWhatTheSuggestionLeavesOut(t *testing.T) {
	root := newProject(t, `
version: 1
tasks:
  lint: {run: make lint}
  unit: {run: "npx vitest run {args}"}
  piped: {run: "npx vitest run | cat"}
  steps: {steps: [{name: one, run: a}, {name: two, run: b}], replaces: [in-steps]}
  group: {parallel: [lint, unit], replaces: [in-group]}
  forward: {parallel: [lint, unit], forward_args: true, replaces: [in-forward]}
  forward-piped: {parallel: [unit, piped], forward_args: true, replaces: [in-forward-piped]}
  compound: {run: "a | b", replaces: [in-compound]}
  chain: {run: "npx vitest run {args}", depends: [lint], replaces: [in-chain]}
  suite: {run: "npx vitest run {args}", shards: 4, replaces: [in-suite]}
`, "web/x.test.ts")
	const noArgs = "It can't take arguments, so it runs all of its tests."

	tests := []struct {
		name, command, want, note string
	}{
		{"steps", "in-steps a.test.ts", "rr steps", noArgs},
		{"steps without arguments", "in-steps", "rr steps", ""},
		{"a parallel task", "in-group a.test.ts", "rr group", noArgs},
		{"a parallel task that forwards them", "in-forward a.test.ts", "rr forward a.test.ts", ""},
		{"a parallel task with a subtask that can't take them", "in-forward-piped a.test.ts", "rr forward-piped", noArgs},
		{"a compound command without {args}", "in-compound a.test.ts", "rr compound", noArgs},
		{"a task with dependencies", "in-chain a.test.ts", "rr chain", noArgs},
		{"a sharded task with arguments", "in-suite web", "rr suite web", ""},
		{"variables", "B=2 A=1 env C=3 in-suite web", "rr suite web", "rr doesn't pass on the variables set in front: A, B, C."},
		{"other commands on the line", "make lint && in-suite; echo done", "rr suite",
			"That replaces only 'in-suite'. Keep the rest of your command line around it."},
		{"a subdirectory", "cd web && in-suite", "rr suite",
			"It runs in the project root, not only in web. To keep to that directory, add its path."},
		{"a subdirectory with a path", "cd web && in-suite x.test.ts", "rr suite web/x.test.ts", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := decide(shellPayload(t, tt.command, root), "", nil)
			assert.Equal(t, tt.want, suggested(t, got))
			assert.Equal(t, tt.note, extraLines(got))
		})
	}

	t.Run("a whole sharded suite says how it runs", func(t *testing.T) {
		got := decide(shellPayload(t, "in-suite", root), "", nil)
		assert.Equal(t, "rr suite", suggested(t, got))
		assert.True(t, strings.HasPrefix(got.Refusal, "Run this through rr so it uses the shared test machines, where the suite runs as 4 shards:\n"), got.Refusal)
	})
}

func TestDecide_TheCommandsOwnProjectDecides(t *testing.T) {
	project := newMonorepo(t)
	elsewhere := t.TempDir()

	t.Run("from outside the project, the suggestion goes there first", func(t *testing.T) {
		got := decide(shellPayload(t, "cd "+project+"/src && vitest run a.test.ts", elsewhere), "", nil)
		assert.Equal(t, "cd "+project+" && rr unit src/a.test.ts", suggested(t, got))
	})
	t.Run("home is where a bare cd and a tilde go", func(t *testing.T) {
		env := map[string]string{"HOME": project}
		for _, command := range []string{"cd && vitest run", "cd ~/src && vitest run"} {
			assert.NotEmpty(t, decide(shellPayload(t, command, elsewhere), "", env).Refusal, command)
		}
	})
	t.Run("a link to the project is the project", func(t *testing.T) {
		link := filepath.Join(elsewhere, "link")
		require.NoError(t, os.Symlink(project, link))
		got := decide(shellPayload(t, "vitest run "+project+"/src/a.test.ts", link), "", nil)
		assert.Equal(t, "rr unit ./src/a.test.ts", suggested(t, got))

		got = decide(shellPayload(t, "cd "+filepath.Join(project, "src")+" && vitest run a.test.ts", link), "", nil)
		assert.Equal(t, "rr unit src/a.test.ts", suggested(t, got))
	})
}

func TestDecide_LocalRunsAreTheCallersChoice(t *testing.T) {
	root := newMonorepo(t)
	allowed := []struct {
		name, command string
		env           map[string]string
	}{
		{"in front of the command", "RR_LOCAL=1 vitest run", nil},
		{"behind env", "env RR_LOCAL=1 vitest run", nil},
		{"in front of the whole line", "RR_LOCAL=1 cd src && vitest run", nil},
		{"in front of a shell", "RR_LOCAL=1 bash -c 'vitest run'", nil},
		{"in shell text", "bash -c 'RR_LOCAL=1 vitest run'", nil},
		{"exported", "export RR_LOCAL=1; vitest run", nil},
		{"in the environment", "vitest run", map[string]string{"RR_LOCAL": "1"}},
		{"in CI", "vitest run", map[string]string{"CI": "true"}},
	}
	for _, tt := range allowed {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, Decision{}, decide(shellPayload(t, tt.command, root), "", tt.env))
		})
	}

	refused := []struct{ name, command string }{
		{"off", "RR_LOCAL=0 vitest run"},
		{"after the command", "vitest run && RR_LOCAL=1 ls"},
		{"in a subshell before it", "(RR_LOCAL=1 ls); vitest run"},
		{"CI only for the command", "CI=1 vitest run"},
	}
	for _, tt := range refused {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, []string{"rr", "unit"}, rrWords(t, decide(shellPayload(t, tt.command, root), "", nil)))
		})
	}
}

func TestDecide_Payloads(t *testing.T) {
	root := newMonorepo(t)

	t.Run("a command as a list of words", func(t *testing.T) {
		payload := shellPayload(t, []string{"bash", "-lc", `vitest run -t "adds one"`}, root)
		assert.Equal(t, []string{"rr", "unit", "--", "-t", "adds one"}, rrWords(t, decide(payload, "", nil)))
	})
	t.Run("no directory", func(t *testing.T) {
		payload := []byte(`{"tool_name":"Bash","tool_input":{"command":"vitest run a.test.ts"}}`)
		assert.Equal(t, []string{"rr", "unit", "src/a.test.ts"}, rrWords(t, decide(payload, filepath.Join(root, "src"), nil)))
	})
	t.Run("another tool", func(t *testing.T) {
		payload := []byte(`{"tool_name":"Edit","tool_input":"vitest run"}`)
		assert.Equal(t, Decision{}, decide(payload, root, nil))
	})

	unreadable := []struct{ name, payload, note string }{
		{"not JSON", "vitest run", "can't read the hook's input as JSON"},
		{"empty", "", "can't read the hook's input as JSON"},
		{"no tool", `{"tool_input":{"command":"vitest run"}}`, "the hook's input has no tool_name"},
		{"no command", `{"tool_name":"Bash","tool_input":{}}`, "the hook's input has no tool_input.command"},
		{"a command of another type", `{"tool_name":"Bash","tool_input":{"command":7}}`, "tool_input.command is neither text nor a list of words"},
		{"input of another type", `{"tool_name":"Bash","tool_input":[]}`, "can't read the hook's input"},
		{"unclosed quote", `{"tool_name":"Bash","tool_input":{"command":"vitest run 'a"}}`, "can't parse the command"},
		{"zsh syntax", `{"tool_name":"Bash","tool_input":{"command":"vitest run &!"}}`, "can't parse the command"},
		{"unreadable shell text", `{"tool_name":"Bash","tool_input":{"command":"bash -c 'vitest run ('"}}`, "can't parse the command"},
	}
	for _, tt := range unreadable {
		t.Run(tt.name+" is let through with a note", func(t *testing.T) {
			got := decide([]byte(tt.payload), root, nil)
			assert.Empty(t, got.Refusal)
			assert.True(t, strings.HasPrefix(got.Note, "let this command run without checking it: "+tt.note), got.Note)
			assert.NotContains(t, got.Note, "\n")
		})
	}
}

func TestDecide_AProjectThatCannotLoadLetsTheCommandRun(t *testing.T) {
	got := Decide(Input{
		Payload:     shellPayload(t, "ls && vitest run", t.TempDir()),
		Getenv:      func(string) string { return "" },
		LoadProject: func(string) (*Project, error) { return nil, errors.New("bad\n  config") },
	})
	assert.Equal(t, Decision{Note: "let this command run without checking it: bad config"}, got)
}

// -u updates snapshots in Vitest and Jest, but picks mocha's test interface,
// so only the program can say whether it has to run here.
func TestDecide_OptionsThatMeanSomethingElseGoToTheHost(t *testing.T) {
	root := newProject(t, `
version: 1
tasks:
  mocha: {run: "mocha {args}", replaces: [mocha]}
  turbo: {run: "turbo test {args}", replaces: [turbo test]}
  py: {run: "python -u run_tests.py", replaces: [python -u run_tests.py]}
`)
	for command, want := range map[string]string{
		"mocha -u tdd":           "rr mocha -- -u tdd",
		"mocha --ui bdd":         "rr mocha -- --ui bdd",
		"turbo test --ui=stream": "rr turbo -- '--ui=stream'",
		"python -u run_tests.py": "rr py",
	} {
		t.Run(command, func(t *testing.T) {
			assert.Equal(t, want, suggested(t, decide(shellPayload(t, command, root), root, nil)))
		})
	}
}
