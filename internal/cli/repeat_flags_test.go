package cli

import (
	"testing"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rr run --repeat refuses a flag it would otherwise drop, before running
// anything, and accepts one left at its default.
func TestRunCommand_RepeatRefusesFlagsItCannotHonor(t *testing.T) {
	tests := []struct {
		name    string
		flags   runCmdFlags
		wantErr string // empty: the runs go ahead
	}{
		{name: "no other flags", flags: runCmdFlags{Repeat: 2}},
		{name: "--pull", flags: runCmdFlags{Repeat: 2, Pull: []string{"x"}}, wantErr: "--pull doesn't work with --repeat"},
		{name: "--pull-dest", flags: runCmdFlags{Repeat: 2, PullDest: "out"}, wantErr: "--pull-dest doesn't work with --repeat"},
		{name: "--tail", flags: runCmdFlags{Repeat: 2, Tail: 5}, wantErr: "--tail doesn't work with --repeat"},
		{name: "--probe-timeout", flags: runCmdFlags{Repeat: 2, ProbeTimeout: "5s"}, wantErr: "--probe-timeout doesn't work with --repeat"},
		{name: "--repeat 1 is a single run", flags: runCmdFlags{Repeat: 1, Tail: 5, ProbeTimeout: "5s"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			withGlobalHosts(t)
			inProject(t, "version: 1\n")
			flags := tt.flags
			flags.Verb, flags.Local = "run", true

			var err error
			_, stderr := runCaptured(t, func() { err = runCommand([]string{"true"}, flags) })

			if tt.wantErr == "" {
				require.NoError(t, err, stderr)
				return
			}
			requireConfigErrorWithSuggestion(t, err, tt.wantErr)
			assert.Empty(t, stderr, "refused before anything ran")
		})
	}
}

// The same for the flags a task has, through its real command, so a flag that
// isn't passed on fails too.
func TestTaskCommand_RepeatRefusesFlagsItCannotHonor(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "no other flags", args: []string{"--repeat", "2"}},
		{name: "--tail", args: []string{"--repeat", "2", "--tail", "5"}, wantErr: "--tail doesn't work with --repeat"},
		{name: "--probe-timeout", args: []string{"--repeat", "2", "--probe-timeout", "5s"}, wantErr: "--probe-timeout doesn't work with --repeat"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withStructuredOutput(t)
			withGlobalHosts(t)
			inProject(t, "version: 1\ntasks:\n  t:\n    run: \"true\"\n")
			cmd := createTaskCommand("t", config.TaskConfig{Run: "true"})
			quietCommand(cmd)
			silence(cmd)
			cmd.SetArgs(append(tt.args, "--local"))

			var err error
			_, stderr := runCaptured(t, func() { err = cmd.Execute() })

			if tt.wantErr == "" {
				require.NoError(t, err, stderr)
				return
			}
			requireConfigErrorWithSuggestion(t, err, tt.wantErr)
			assert.Empty(t, stderr, "refused before anything ran")
		})
	}
}

// --repeat refuses a task with dependencies whether or not --skip-deps is
// there, so the error doesn't suggest it.
func TestRunTaskRepeated_DependenciesSuggestion(t *testing.T) {
	withStructuredOutput(t)
	withGlobalHosts(t)
	inProject(t, "version: 1\ntasks:\n  prep:\n    run: \"true\"\n  t:\n    depends: [prep]\n    run: \"true\"\n")

	_, err := runTaskRepeated("t", nil, 2, "", "", nil, true, nil)

	requireConfigErrorWithSuggestion(t, err, "tasks that have dependencies")
	assert.NotContains(t, err.Error(), "--skip-deps")
}

// silence stops cobra from printing errors and usage itself, as the root
// command does.
func silence(cmd *cobra.Command) {
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
}
