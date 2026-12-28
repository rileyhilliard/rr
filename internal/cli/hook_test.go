package cli

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"mvdan.cc/sh/v3/shell"
)

const hookHosts = `
version: 1
hosts:
  box: {ssh: [box.invalid], dir: "~/rr/${PROJECT}"}
`

const hookProject = `
version: 1
tasks:
  test: {run: "npx vitest run {args}", replaces: [vitest run]}
`

const hookRefusal = `Run this through rr so it uses the shared test machines:
  rr test
The 'test' task replaces 'vitest run' here (.rr.yaml). To run it on this machine anyway, put RR_LOCAL=1 in front.
`

// rrOutput is everything one rr process left behind.
type rrOutput struct {
	stdout, stderr string
	code           int
}

// runRR runs rr as its own process in dir, with stdin. CI and RR_LOCAL are
// taken out of its environment, since they switch the hook off.
func runRR(t *testing.T, dir, stdin string, args ...string) rrOutput {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); name != "CI" && name != "RR_LOCAL" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, runCLIEnv+"=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if !stderrors.As(err, &exit) {
		require.NoError(t, err)
	}
	return rrOutput{stdout: stdout.String(), stderr: stderr.String(), code: cmd.ProcessState.ExitCode()}
}

func hookPayload(t *testing.T, command, dir string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"tool_name": "Bash", "tool_input": map[string]string{"command": command}, "cwd": dir,
	})
	require.NoError(t, err)
	return string(payload)
}

func TestHook_ExitCodeAndStreams(t *testing.T) {
	allowed := rrOutput{}
	refused := rrOutput{stderr: hookRefusal, code: 2}
	tests := []struct {
		name, global, project, command string
		want                           rrOutput
	}{
		{"a replaced command is refused on stderr", hookHosts, hookProject, "npx vitest run", refused},
		{"another command runs", hookHosts, hookProject, "grep vitest .", allowed},
		{"config warnings stay out of the refusal", hookHosts, hookProject + "unknown_key: 1\n", "vitest run", refused},
		{"no host is configured", "version: 1\n", hookProject, "vitest run", allowed},
		{"the project runs locally by design", hookHosts, hookProject + "local_fallback: true\n", "vitest run", allowed},
		{"no task replaces anything, whatever else is wrong", hookHosts, "version: 1\nhosts: [elsewhere]\n", "vitest run", allowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeGlobalConfig(t, tt.global)
			dir := inProject(t, tt.project)
			assert.Equal(t, tt.want, runRR(t, dir, hookPayload(t, tt.command, dir), "hook"))
		})
	}
}

func TestHook_ProblemsLetTheCommandRunAndSayWhy(t *testing.T) {
	tests := []struct {
		name, project, payload string
		want                   string // in the note
	}{
		{"a payload that isn't JSON", hookProject, "vitest run", "can't read the hook's input as JSON"},
		{"a command that can't be parsed", hookProject, hookPayload(t, "vitest run '", ""), "can't parse the command"},
		{"a host this machine doesn't know", hookProject + "hosts: [elsewhere]\n", hookPayload(t, "vitest run", ""), "Project references host 'elsewhere'"},
		{"an invalid config", hookProject + "  other: {run: x, replaces: [vitest run]}\n", hookPayload(t, "vitest run", ""), "both replace 'vitest run'"},
		{"a config that isn't YAML", "tasks: [", hookPayload(t, "vitest run", ""), "Couldn't read the config file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeGlobalConfig(t, hookHosts)
			got := runRR(t, inProject(t, tt.project), tt.payload, "hook")

			assert.Zero(t, got.code)
			assert.Empty(t, got.stdout)
			assert.True(t, strings.HasPrefix(got.stderr, "rr hook: let this command run without checking it: "), got.stderr)
			assert.Contains(t, got.stderr, tt.want)
			assert.Equal(t, 1, strings.Count(got.stderr, "\n"), "one line: %q", got.stderr)
		})
	}
}

func TestHook_UnreadableStdinLetsTheCommandRun(t *testing.T) {
	var stderr bytes.Buffer
	code := runHook(iotest.ErrReader(stderrors.New("pipe closed")), &stderr)
	assert.Zero(t, code)
	assert.Equal(t, "rr hook: let this command run without checking it: can't read stdin: pipe closed\n", stderr.String())
}

// Exit code 2 is a refusal, and it's also what a Go panic exits with.
func TestHook_APanicLetsTheCommandRun(t *testing.T) {
	var stderr bytes.Buffer
	code := runHook(panickingReader{}, &stderr)
	assert.Zero(t, code)
	assert.Equal(t, "rr hook: let this command run without checking it: internal error: broken\n", stderr.String())
}

type panickingReader struct{}

func (panickingReader) Read([]byte) (int, error) { panic("broken") }

// The project is the one around the command's directory, and the suggestion
// has to work as printed: this runs it, on a host that is this machine.
func TestHook_SuggestedCommandRuns(t *testing.T) {
	writeGlobalConfig(t, "version: 1\nhosts:\n  here: {local: true}\n")
	project := inProject(t, `
version: 1
lock: {enabled: false}
tasks:
  test: {run: "printf '<%s>' {args}", replaces: [vitest run]}
`)
	require.NoError(t, os.MkdirAll(filepath.Join(project, "web"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(project, "web", "a.test.ts"), nil, 0o600))

	refused := runRR(t, t.TempDir(), hookPayload(t, `cd web && vitest run a.test.ts --bail 1 -t "it's \$5"`, project), "hook")
	require.Equal(t, 2, refused.code, refused.stderr)
	line := strings.TrimSpace(strings.Split(refused.stderr, "\n")[1])
	words, err := shell.Split(line)
	require.NoError(t, err, line)
	require.Equal(t, "rr", words[0])

	got := runRR(t, project, "", words[1:]...)
	assert.Zero(t, got.code, got.stderr)
	assert.Contains(t, got.stdout, "<web/a.test.ts><--bail><1><-t><it's $5>")
}

func TestHook_HelpShowsTheSettings(t *testing.T) {
	got := runRR(t, t.TempDir(), "", "hook", "--help")
	assert.Zero(t, got.code)
	start, end := strings.Index(got.stdout, "  {\n"), strings.Index(got.stdout, "\n  }\n")
	require.True(t, start >= 0 && end > start, got.stdout)
	assert.JSONEq(t, `{"hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "rr hook"}]}]}}`,
		got.stdout[start:end+len("\n  }")])
}
