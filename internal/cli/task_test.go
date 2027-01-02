package cli

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/ui"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Note: formatHosts functionality moved to internal/util.JoinOrNone
// Tests for that are in internal/util/strings_test.go

func TestBuildTaskLongDescription_WithRun(t *testing.T) {
	task := config.TaskConfig{
		Run:         "make test",
		Description: "Run all tests",
	}

	desc := buildTaskLongDescription("test", task)

	assert.Contains(t, desc, "Run the 'test' task")
	assert.Contains(t, desc, "Run all tests")
	assert.Contains(t, desc, "Command: make test")
}

func TestBuildTaskLongDescription_WithSteps(t *testing.T) {
	task := config.TaskConfig{
		Description: "Deploy the application",
		Steps: []config.TaskStep{
			{Name: "build", Run: "make build"},
			{Name: "deploy", Run: "kubectl apply -f deploy.yaml"},
			{Run: "echo done"}, // unnamed step
		},
	}

	desc := buildTaskLongDescription("deploy", task)

	assert.Contains(t, desc, "Run the 'deploy' task")
	assert.Contains(t, desc, "Deploy the application")
	assert.Contains(t, desc, "Steps:")
	assert.Contains(t, desc, "1. build: make build")
	assert.Contains(t, desc, "2. deploy: kubectl apply -f deploy.yaml")
	assert.Contains(t, desc, "3. step 3: echo done")
}

func TestBuildTaskLongDescription_WithHostRestriction(t *testing.T) {
	task := config.TaskConfig{
		Run:   "make deploy",
		Hosts: []string{"prod-server", "staging-server"},
	}

	desc := buildTaskLongDescription("deploy", task)

	assert.Contains(t, desc, "Restricted to hosts: prod-server, staging-server")
}

func TestBuildTaskLongDescription_NoDescription(t *testing.T) {
	task := config.TaskConfig{
		Run: "echo hello",
	}

	desc := buildTaskLongDescription("greet", task)

	assert.Contains(t, desc, "Run the 'greet' task")
	assert.Contains(t, desc, "Command: echo hello")
	// Should not have double newlines from missing description
	assert.NotContains(t, desc, "\n\n\n")
}

func TestCreateTaskCommand_BasicCommand(t *testing.T) {
	task := config.TaskConfig{
		Run:         "make test",
		Description: "Run tests",
	}

	cmd := createTaskCommand("test", task)

	assert.Equal(t, "test [args...]", cmd.Use)
	assert.Equal(t, "Run tests", cmd.Short)
	assert.NotNil(t, cmd.RunE)
}

func TestCreateTaskCommand_EmptyDescription(t *testing.T) {
	task := config.TaskConfig{
		Run: "make build",
	}

	cmd := createTaskCommand("build", task)

	assert.Equal(t, "build [args...]", cmd.Use)
	assert.Equal(t, "Run the 'build' task", cmd.Short)
}

func TestCreateTaskCommand_HasExpectedFlags(t *testing.T) {
	task := config.TaskConfig{
		Run: "echo test",
	}

	cmd := createTaskCommand("mytask", task)

	hostFlag := cmd.Flags().Lookup("host")
	require.NotNil(t, hostFlag, "should have --host flag")
	assert.Equal(t, "string", hostFlag.Value.Type())
	assert.Empty(t, hostFlag.DefValue)

	tagFlag := cmd.Flags().Lookup("tag")
	require.NotNil(t, tagFlag, "should have --tag flag")
	assert.Equal(t, "string", tagFlag.Value.Type())

	probeFlag := cmd.Flags().Lookup("probe-timeout")
	require.NotNil(t, probeFlag, "should have --probe-timeout flag")
	assert.Equal(t, "string", probeFlag.Value.Type())
}

func TestRegisterTaskCommands_NilConfig(t *testing.T) {
	// Should not panic
	RegisterTaskCommands(nil)
}

func TestRegisterTaskCommands_NilTasks(t *testing.T) {
	cfg := &config.Config{
		Tasks: nil,
	}

	// Should not panic
	RegisterTaskCommands(cfg)
}

func TestTaskOptions_Defaults(t *testing.T) {
	opts := TaskOptions{}

	assert.Empty(t, opts.TaskName)
	assert.Empty(t, opts.Host)
	assert.Empty(t, opts.Tag)
	assert.Zero(t, opts.ProbeTimeout)
	assert.False(t, opts.SkipSync)
	assert.False(t, opts.SkipLock)
	assert.False(t, opts.DryRun)
	assert.Empty(t, opts.WorkingDir)
	assert.False(t, opts.Quiet)
}

func TestTaskOptions_WithValues(t *testing.T) {
	opts := TaskOptions{
		TaskName:   "deploy",
		Host:       "prod",
		Tag:        "critical",
		SkipSync:   true,
		SkipLock:   true,
		DryRun:     true,
		WorkingDir: "/app",
		Quiet:      true,
	}

	assert.Equal(t, "deploy", opts.TaskName)
	assert.Equal(t, "prod", opts.Host)
	assert.Equal(t, "critical", opts.Tag)
	assert.True(t, opts.SkipSync)
	assert.True(t, opts.SkipLock)
	assert.True(t, opts.DryRun)
	assert.Equal(t, "/app", opts.WorkingDir)
	assert.True(t, opts.Quiet)
}

// captureStdout captures stdout during function execution and returns the output.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)

	os.Stdout = w

	fn()

	w.Close()
	os.Stdout = oldStdout

	var buf bytes.Buffer
	_, err = io.Copy(&buf, r)
	require.NoError(t, err)

	return buf.String()
}

func TestRenderTaskHeader(t *testing.T) {
	tests := []struct {
		name        string
		taskName    string
		task        *config.TaskConfig
		command     string // defaults to task.Run
		wantStrings []string
	}{
		{
			name:        "shows the command with args applied",
			taskName:    "hi",
			task:        &config.TaskConfig{Run: "echo hi {args}"},
			command:     "echo hi 'there'",
			wantStrings: []string{"Task:", "hi", "$", "echo hi 'there'"},
		},
		{
			name:     "simple run command with description",
			taskName: "test",
			task: &config.TaskConfig{
				Run:         "make test",
				Description: "Run unit tests",
			},
			wantStrings: []string{"Task:", "test", "Run unit tests", "$", "make test"},
		},
		{
			name:     "run command without description",
			taskName: "build",
			task: &config.TaskConfig{
				Run: "make build",
			},
			wantStrings: []string{"Task:", "build", "$", "make build"},
		},
		{
			name:     "multi-step task",
			taskName: "deploy",
			task: &config.TaskConfig{
				Description: "Deploy to production",
				Steps: []config.TaskStep{
					{Name: "build", Run: "make build"},
					{Name: "push", Run: "docker push"},
					{Name: "apply", Run: "kubectl apply"},
				},
			},
			wantStrings: []string{"Task:", "deploy", "Deploy to production", "(3 steps)"},
		},
		{
			name:     "multi-step task without description",
			taskName: "pipeline",
			task: &config.TaskConfig{
				Steps: []config.TaskStep{
					{Name: "step1", Run: "echo 1"},
					{Name: "step2", Run: "echo 2"},
				},
			},
			wantStrings: []string{"Task:", "pipeline", "(2 steps)"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			pd := ui.NewPhaseDisplay(&buf)

			command := tt.command
			if command == "" {
				command = tt.task.Run
			}
			output := captureStdout(t, func() {
				renderTaskHeader(pd, tt.taskName, tt.task, command)
			})

			// Combine both outputs (stdout and buffer from PhaseDisplay)
			combined := output + buf.String()

			for _, want := range tt.wantStrings {
				assert.Contains(t, combined, want, "output should contain %q", want)
			}
		})
	}
}

func TestRenderTaskHeader_EmptyTask(t *testing.T) {
	var buf bytes.Buffer
	pd := ui.NewPhaseDisplay(&buf)

	// Task with neither Run nor Steps should produce no output
	task := &config.TaskConfig{}

	output := captureStdout(t, func() {
		renderTaskHeader(pd, "empty", task, "")
	})

	combined := output + buf.String()

	// Should not contain "Task:" since there's nothing to render
	assert.NotContains(t, combined, "Task:")
}

func TestRenderTaskSummary(t *testing.T) {
	tests := []struct {
		name        string
		result      *exec.TaskResult
		taskName    string
		totalTime   time.Duration
		execTime    time.Duration
		host        string
		wantStrings []string
		wantSymbol  string
	}{
		{
			name: "successful task",
			result: &exec.TaskResult{
				ExitCode:   0,
				FailedStep: -1,
			},
			taskName:    "test",
			totalTime:   5 * time.Second,
			execTime:    3 * time.Second,
			host:        "my-server",
			wantStrings: []string{"test", "completed", "my-server", "5.0s total", "3.0s exec"},
			wantSymbol:  ui.SymbolSuccess,
		},
		{
			name: "failed simple task",
			result: &exec.TaskResult{
				ExitCode:   1,
				FailedStep: -1,
			},
			taskName:    "build",
			totalTime:   2 * time.Second,
			execTime:    1 * time.Second,
			host:        "build-server",
			wantStrings: []string{"build", "failed", "build-server", "exit code 1", "2.0s"},
			wantSymbol:  ui.SymbolFail,
		},
		{
			name: "failed multi-step task",
			result: &exec.TaskResult{
				ExitCode:   2,
				FailedStep: 1,
				StepResults: []exec.StepResult{
					{Name: "init", ExitCode: 0},
					{Name: "compile", ExitCode: 2},
				},
			},
			taskName:    "deploy",
			totalTime:   10 * time.Second,
			execTime:    8 * time.Second,
			host:        "prod-server",
			wantStrings: []string{"deploy", "failed", "step 'compile'", "prod-server", "exit code 2"},
			wantSymbol:  ui.SymbolFail,
		},
		{
			name: "success with fractional seconds",
			result: &exec.TaskResult{
				ExitCode:   0,
				FailedStep: -1,
			},
			taskName:    "quick",
			totalTime:   1500 * time.Millisecond,
			execTime:    750 * time.Millisecond,
			host:        "fast-host",
			wantStrings: []string{"quick", "completed", "fast-host", "1.5s total", "0.8s exec"},
			wantSymbol:  ui.SymbolSuccess,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			pd := ui.NewPhaseDisplay(&buf)

			output := captureStdout(t, func() {
				renderTaskSummary(pd, tt.result, tt.taskName, tt.totalTime, tt.execTime, tt.host)
			})

			for _, want := range tt.wantStrings {
				assert.Contains(t, output, want, "output should contain %q", want)
			}

			assert.Contains(t, output, tt.wantSymbol, "output should contain symbol %q", tt.wantSymbol)
		})
	}
}

func TestRenderTaskSummary_MultiStepFirstStepFails(t *testing.T) {
	var buf bytes.Buffer
	pd := ui.NewPhaseDisplay(&buf)

	result := &exec.TaskResult{
		ExitCode:   1,
		FailedStep: 0,
		StepResults: []exec.StepResult{
			{Name: "setup", ExitCode: 1},
			{Name: "build", ExitCode: 0},
		},
	}

	output := captureStdout(t, func() {
		renderTaskSummary(pd, result, "pipeline", 5*time.Second, 2*time.Second, "test-host")
	})

	assert.Contains(t, output, "pipeline")
	assert.Contains(t, output, "failed")
	assert.Contains(t, output, "step 'setup'")
	assert.Contains(t, output, ui.SymbolFail)
}

func TestCreateParallelTaskCommand_RejectsExtraArgs(t *testing.T) {
	task := config.TaskConfig{
		Description: "Run tests in parallel",
		Parallel:    []string{"subtask-a", "subtask-b"},
	}

	cmd := createParallelTaskCommand("test-backend", task)

	// Execute with extra args — should return a helpful error
	cmd.SetArgs([]string{"extra", "arg"})
	err := cmd.Execute()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "parallel task 'test-backend' doesn't accept extra arguments")
	assert.Contains(t, err.Error(), "extra arg")
}

func TestCreateParallelTaskCommand_AcceptsNoArgs(t *testing.T) {
	task := config.TaskConfig{
		Description: "Run tests in parallel",
		Parallel:    []string{"subtask-a"},
	}

	cmd := createParallelTaskCommand("test-backend", task)

	// RunE will fail because there's no real config, but the error should NOT
	// be about argument rejection — args were accepted, config loading failed.
	cmd.SetArgs([]string{})
	err := cmd.Execute()

	// If there's an error it should be about config/hosts, not about argument rejection
	if err != nil {
		assert.NotContains(t, err.Error(), "doesn't accept extra arguments")
	}
}

func TestCreateParallelTaskCommand_ForwardArgsAcceptsArgs(t *testing.T) {
	task := config.TaskConfig{
		Description: "Run tests in parallel",
		Parallel:    []string{"subtask-a"},
		ForwardArgs: true,
	}

	cmd := createParallelTaskCommand("test-backend", task)

	// With forward_args, extra args should NOT produce the arg-rejection error.
	// RunE may fail due to no config, but not due to arg rejection.
	cmd.SetArgs([]string{"-k", "bond"})
	err := cmd.Execute()

	if err != nil {
		assert.NotContains(t, err.Error(), "doesn't accept extra arguments",
			"forward_args task should accept extra arguments")
	}
}

func TestCreateParallelTaskCommand_ForwardArgsUseLine(t *testing.T) {
	taskWithForward := config.TaskConfig{
		Parallel:    []string{"sub"},
		ForwardArgs: true,
	}
	taskWithoutForward := config.TaskConfig{
		Parallel: []string{"sub"},
	}

	cmdWith := createParallelTaskCommand("test", taskWithForward)
	cmdWithout := createParallelTaskCommand("test", taskWithoutForward)

	assert.Contains(t, cmdWith.Use, "[args...]",
		"forward_args task should show [args...] in Use string")
	assert.NotContains(t, cmdWithout.Use, "[args...]",
		"regular parallel task should not show [args...] in Use string")
}

// TestTaskCommand_UnknownFlagHint verifies that flag-looking task args get
// a hint about the '--' separator instead of a bare cobra parse error.
func TestTaskCommand_UnknownFlagHint(t *testing.T) {
	task := config.TaskConfig{Run: "pytest {args}"}
	cmd := createTaskCommand("my-task", task)
	cmd.SetArgs([]string{"-k", "foo"})
	execErr := cmd.Execute()
	require.Error(t, execErr)
	assert.Contains(t, execErr.Error(), "unknown shorthand flag")
	assert.Contains(t, execErr.Error(), "rr my-task -- <args>")
}

// TestTaskCommand_KnownFlagsStillParse verifies the flag error hint doesn't
// interfere with rr's own flags.
func TestTaskCommand_KnownFlagsStillParse(t *testing.T) {
	task := config.TaskConfig{Run: "pytest {args}"}
	cmd := createTaskCommand("my-task", task)
	require.NoError(t, cmd.Flags().Parse([]string{"--local", "--tail", "5"}))
}

// TestTaskCommand_RootShortFlagsDontEatTaskArgs is the B5 contract: on a
// single task registered under rootCmd, a flag-looking arg either reaches
// the task (after '--') or fails with the '--' hint. It must never be
// silently consumed by a root flag.
func TestTaskCommand_RootShortFlagsDontEatTaskArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantHint bool     // parse fails with the '--' hint
		wantArgs []string // otherwise, the args the task receives
	}{
		{name: "-v", args: []string{"--local", "-v"}, wantHint: true},
		{name: "-x", args: []string{"-x"}, wantHint: true},
		{name: "-k foo", args: []string{"-k", "foo"}, wantHint: true},
		{name: "-v after --", args: []string{"--local", "--", "-v"}, wantArgs: []string{"-v"}},
		{name: "-k foo after --", args: []string{"--", "-k", "foo"}, wantArgs: []string{"-k", "foo"}},
		{name: "--verbose still parses as rr flag", args: []string{"--verbose"}, wantArgs: []string{}},
		{name: "-q stays an rr flag", args: []string{"-q"}, wantArgs: []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := createTaskCommand("hi", config.TaskConfig{Run: "echo hi"})
			rootCmd.AddCommand(cmd)
			prevVerbose, prevQuiet := verbose, quiet
			t.Cleanup(func() {
				rootCmd.RemoveCommand(cmd)
				verbose, quiet = prevVerbose, prevQuiet
			})

			parseErr := cmd.ParseFlags(tt.args)
			if tt.wantHint {
				require.Error(t, parseErr, "flag-looking arg was silently consumed")
				hinted := cmd.FlagErrorFunc()(cmd, parseErr)
				require.Error(t, hinted)
				assert.Contains(t, hinted.Error(), "rr hi -- <args>")
				return
			}
			require.NoError(t, parseErr)
			assert.Equal(t, tt.wantArgs, cmd.Flags().Args())
		})
	}
}

// The help has to say what a run does with args: where they go in the command, and
// that flag-looking ones come after --.
func TestBuildTaskLongDescription_Args(t *testing.T) {
	deps := []config.DependencyItem{{Task: "prep"}}
	tests := []struct {
		name string
		task config.TaskConfig
		want string
	}{
		{"at the end", config.TaskConfig{Run: "go test ./..."}, "Extra arguments go to the command.\nExample: rr test -- -v  =>  go test ./... -v\n"},
		{"in their place", config.TaskConfig{Run: "pytest {args:-.} | tee log"}, "Extra arguments go to the command.\nExample: rr test -- -v  =>  pytest -v | tee log\n"},
		{"nowhere in a compound command", config.TaskConfig{Run: "make && make test"}, "it only takes extra arguments with an {args} placeholder.\n"},
		{"only without the dependencies", config.TaskConfig{Run: "go test ./...", Depends: deps},
			"A run with the dependencies ignores them.\nExample: rr test --skip-deps -- -v  =>  go test ./... -v\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desc := buildTaskLongDescription("test", tt.task)
			assert.Contains(t, desc, tt.want)
			assert.LessOrEqual(t, strings.Count(desc, "Example: "), 1)
		})
	}
}

// TestParallelTaskCommand_UnknownFlagHint is C5: a flag-looking arg on a
// parallel task gets a hint instead of a bare cobra parse error. With
// forward_args it's the '--' hint single tasks give; without it, the hint
// says to turn forward_args on first.
func TestParallelTaskCommand_UnknownFlagHint(t *testing.T) {
	tests := []struct {
		name        string
		forwardArgs bool
		args        []string
		wantHint    []string
	}{
		{
			name:        "forward_args: -- hint",
			forwardArgs: true,
			args:        []string{"-k", "foo"},
			wantHint:    []string{"rr all -- <args>"},
		},
		{
			name:     "no forward_args: says to enable it",
			args:     []string{"-x"},
			wantHint: []string{"forward_args: true", "rr all -- <args>"},
		},
		{
			name:     "no forward_args, long flag",
			args:     []string{"--lf"},
			wantHint: []string{"forward_args: true"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := createParallelTaskCommand("all", config.TaskConfig{Parallel: []string{"a"}, ForwardArgs: tt.forwardArgs})
			parseErr := cmd.ParseFlags(tt.args)
			require.Error(t, parseErr)
			hinted := cmd.FlagErrorFunc()(cmd, parseErr)
			require.Error(t, hinted)
			assert.Contains(t, hinted.Error(), "unknown")
			for _, h := range tt.wantHint {
				assert.Contains(t, hinted.Error(), h)
			}
		})
	}
}

// TestParallelTaskCommand_KnownFlagsStillParse checks the hint doesn't get
// in the way of the parallel task's own flags.
func TestParallelTaskCommand_KnownFlagsStillParse(t *testing.T) {
	cmd := createParallelTaskCommand("all", config.TaskConfig{Parallel: []string{"a"}})
	require.NoError(t, cmd.Flags().Parse([]string{"--local", "--fail-fast", "--max-parallel", "2"}))
}
