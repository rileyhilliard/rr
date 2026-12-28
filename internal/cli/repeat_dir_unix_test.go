//go:build !windows

package cli

// Where rr run --repeat runs its command. A repeated run uses the directory a
// single run would, whichever kind of host it lands on.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
)

// repeatDirs are the directories in the project and on every remote. The
// quote and space check that the cd is quoted.
var repeatDirs = []string{"sub/deep", "it's other", "tools"}

// repeatFixture is a project and the root its repeated runs start from: the
// host's dir on a remote, and the project itself on this machine.
type repeatFixture struct {
	projectDir string
	runRoot    string
	outFile    string // each run appends its directory here
	flags      runCmdFlags
}

// repeatTargets are the kinds of place a repeated run can land. The remotes
// have different kinds of dir: absolute, under ~, and relative to home.
var repeatTargets = []string{"box-a", "box-b", "box-c", "dev", "bare local"}

// repeatSetup is the setup configured for a fixture. project defaults to
// sourcing a file by relative path, so every run needs setup to start at the
// root.
type repeatSetup struct {
	project string // defaults.setup
	host    string // setup_commands of each host
}

// setupInTools leaves the shell in tools/ when it's done.
const setupInTools = "cd tools && . ./env.sh"

// startRepeatFixture sets up target and moves the test to the project root.
// The remotes are an in-process SSH server that really runs the commands, and
// rsync does nothing, so what's on the remote is what the fixture put there.
func startRepeatFixture(t *testing.T, target string, setup repeatSetup) repeatFixture {
	t.Helper()
	if setup.project == "" {
		setup.project = ". ./env.sh"
	}
	hostSetup := ""
	if setup.host != "" {
		hostSetup = "    setup_commands: ['" + setup.host + "']\n"
	}
	withStructuredOutput(t)
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	remoteA := filepath.Join(scratch, "remote-a")

	hosts := fmt.Sprintf("  box-a:\n    ssh: [box-a]\n    dir: %s\n%s  box-b:\n    ssh: [box-b]\n    dir: ~/remote-b\n%s  box-c:\n    ssh: [box-c]\n    dir: remote-c\n%s", remoteA, hostSetup, hostSetup, hostSetup)
	projectHost, flags := target, runCmdFlags{Verb: "run", Repeat: 2}
	switch target {
	case "dev":
		hosts += "  dev:\n    local: true\n" + hostSetup
	case "bare local":
		projectHost, flags.Local = "box-a", true
	}
	writeGlobalConfig(t, "version: 1\nhosts:\n"+hosts)
	home, err := filepath.EvalSymlinks(os.Getenv("HOME"))
	require.NoError(t, err)

	projectDir, err := filepath.EvalSymlinks(inProject(t, fmt.Sprintf(`version: 1
hosts: [%s]
lock:
  dir: %s
defaults:
  setup:
    - %s
`, projectHost, filepath.Join(scratch, "locks"), setup.project)))
	require.NoError(t, err)

	runRoot := projectDir
	switch target {
	case "box-a":
		runRoot = remoteA
	case "box-b":
		runRoot = filepath.Join(home, "remote-b")
	case "box-c":
		runRoot = filepath.Join(home, "remote-c")
	}
	if runRoot != projectDir {
		scriptRsync(t, "exit 0")
		writeTestSSHConfig(t, "box-a box-b box-c", (&pullTestHost{}).serve(t))
	}
	for _, root := range []string{projectDir, runRoot} {
		for _, dir := range repeatDirs {
			require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
		}
		for _, dir := range []string{".", "tools"} {
			require.NoError(t, os.WriteFile(filepath.Join(root, dir, "env.sh"), []byte("export SETUP_RAN=yes\n"), 0o644))
		}
	}
	return repeatFixture{projectDir: projectDir, runRoot: runRoot, outFile: filepath.Join(scratch, "out"), flags: flags}
}

// run repeats a command that records its directory, called from the from
// directory of the project, and returns the events and the error.
func (f repeatFixture) run(t *testing.T, from, cwd string) ([]PhaseEvent, error) {
	t.Helper()
	t.Chdir(filepath.Join(f.projectDir, from))
	flags := f.flags
	flags.RemoteCWD = cwd
	var err error
	_, stderr := runCaptured(t, func() {
		err = runCommand([]string{fmt.Sprintf(`echo "$SETUP_RAN $(pwd -P)" >> '%s'`, f.outFile)}, flags)
	})
	return parseEvents(t, stderr), err
}

// assertRanIn checks that both runs were in dir under the run root, after
// setup.
func (f repeatFixture) assertRanIn(t *testing.T, dir string) {
	t.Helper()
	want := "yes " + filepath.Join(f.runRoot, dir)
	assert.Equal(t, []string{want, want}, strings.Split(readTrimmed(t, f.outFile), "\n"))
}

func TestRunRepeated_Directory(t *testing.T) {
	tests := []struct {
		name     string
		from     string
		cwd      string
		setup    repeatSetup
		want     string
		wantAuto string // the remote_cwd reported, for a directory rr inferred
	}{
		{name: "project root", from: ".", want: "."},
		{name: "caller's subdirectory", from: "sub/deep", want: "sub/deep", wantAuto: "sub/deep"},
		{name: "--cwd replaces the caller's subdirectory", from: "sub", cwd: "it's other", want: "it's other"},
		{name: "--cwd . is the project root", from: "sub", cwd: ".", want: "."},
		{name: "caller's subdirectory, setup ends elsewhere", from: "sub", setup: repeatSetup{project: setupInTools}, want: "sub", wantAuto: "sub"},
		{name: "--cwd, setup ends elsewhere", from: ".", cwd: "sub", setup: repeatSetup{project: setupInTools}, want: "sub"},
		{name: "--cwd ., setup ends elsewhere", from: ".", cwd: ".", setup: repeatSetup{project: setupInTools}, want: "."},
		{name: "host setup ends elsewhere", from: "sub", setup: repeatSetup{host: setupInTools}, want: "sub", wantAuto: "sub"},
	}
	for _, target := range repeatTargets {
		for _, tt := range tests {
			t.Run(target+"/"+tt.name, func(t *testing.T) {
				f := startRepeatFixture(t, target, tt.setup)

				events, err := f.run(t, tt.from, tt.cwd)

				require.NoError(t, err, "%+v", events)
				f.assertRanIn(t, tt.want)
				var reported string
				for _, ev := range eventsWith(events, "exec", "info") {
					reported, _ = ev.Details["remote_cwd"].(string)
				}
				assert.Equal(t, tt.wantAuto, reported)
			})
		}
	}
}

// The caller's directory can be missing on the remote (excluded from sync).
// It's rr's inference, so the runs go ahead at the root with a warning: in each
// log, and once for all the runs.
func TestRunRepeated_SubdirectoryMissingOnRemote(t *testing.T) {
	f := startRepeatFixture(t, "box-a", repeatSetup{project: setupInTools})
	require.NoError(t, os.Mkdir(filepath.Join(f.projectDir, "unsynced"), 0o755))

	events, err := f.run(t, "unsynced", "")

	require.NoError(t, err, "%+v", events)
	f.assertRanIn(t, ".")
	runLogs, err := filepath.Glob(filepath.Join(os.Getenv("HOME"), ".rr", "logs", "repeat-*", "run-*.log"))
	require.NoError(t, err)
	require.Len(t, runLogs, 2)
	for _, log := range runLogs {
		assert.Contains(t, readTrimmed(t, log), "unsynced/ isn't on the remote")
	}
	warnings := eventsWith(events, "exec", "warn")
	require.Len(t, warnings, 1)
	assert.Equal(t, "unsynced", warnings[0].Details["missing_dir"])
	assert.Equal(t, []interface{}{"box-a"}, warnings[0].Details["hosts"])
	assert.Contains(t, warnings[0].Details["message"], "unsynced/ isn't on box-a")
}

// A --cwd that leaves the project root and comes back is inside it, as for a
// single run.
func TestRunRepeated_CWDBackIntoTheRoot(t *testing.T) {
	f := startRepeatFixture(t, "box-a", repeatSetup{})

	events, err := f.run(t, ".", "../remote-a/sub")

	require.NoError(t, err, "%+v", events)
	f.assertRanIn(t, "sub")
}

// --cwd is a direct request, so one that can't be used never runs the command
// somewhere else.
func TestRunRepeated_UnusableCWD(t *testing.T) {
	tests := []struct {
		name    string
		target  string
		cwd     string
		wantErr string // empty: the runs start and fail on the host
	}{
		{name: "escapes on a remote", target: "box-a", cwd: "sub/../../box", wantErr: "escapes the remote project root"},
		{name: "escapes on a remote behind a slash", target: "box-a", cwd: "/../sub", wantErr: "escapes the remote project root"},
		{name: "escapes with no host", target: "bare local", cwd: "..", wantErr: "escapes the project root"},
		{name: "missing on a remote", target: "box-a", cwd: "gone"},
		{name: "missing with no host", target: "bare local", cwd: "gone", wantErr: "doesn't exist in the project"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := startRepeatFixture(t, tt.target, repeatSetup{})

			events, err := f.run(t, ".", tt.cwd)

			require.Error(t, err)
			assert.NoFileExists(t, f.outFile, "the command must not run")
			if tt.wantErr != "" {
				requireConfigErrorWithSuggestion(t, err, tt.wantErr)
				return
			}
			code, ok := errors.GetExitCode(err)
			assert.True(t, ok, "want an exit status, got: %v", err)
			assert.Equal(t, 1, code)
			assert.EqualValues(t, 2, resultEvent(t, events).Details["failed"])
		})
	}
}

// The test framework is recognized from the user's command, not from the cd
// rr puts before it: a directory named after another framework would hide
// that these runs tested nothing.
func TestRunRepeated_DirectoryNameIsNotTheTestFramework(t *testing.T) {
	f := startRepeatFixture(t, "bare local", repeatSetup{})
	dir := filepath.Join(f.projectDir, "pytest-plugin")
	require.NoError(t, os.Mkdir(dir, 0o755))
	t.Chdir(dir)

	var err error
	_, stderr := runCaptured(t, func() {
		err = runCommand([]string{`printf '?   \texample\t[no test files]\n'`}, f.flags)
	})

	require.NoError(t, err, stderr)
	assert.Equal(t, true, resultEvent(t, parseEvents(t, stderr)).Details["no_tests"])
}
