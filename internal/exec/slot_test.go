package exec

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/host"
)

const echoSlot = `echo "$RR_SLOT of $RR_SLOTS"`

// Everything a task runs sees the run's slot, in every shell, and the env of
// the config can't change it.
func TestExecuteTask_Slot(t *testing.T) {
	tests := []struct {
		name  string
		task  config.TaskConfig
		setup []string // setup_commands
		slot  Slot
		want  string
	}{
		{name: "command", task: config.TaskConfig{Run: echoSlot}, slot: Slot{Index: 2, Count: 4}, want: "2 of 4\n"},
		{name: "steps", task: config.TaskConfig{Steps: []config.TaskStep{{Run: echoSlot}, {Run: echoSlot}}}, slot: Slot{Index: 2, Count: 4}, want: "2 of 4\n2 of 4\n"},
		{name: "setup", task: config.TaskConfig{Setup: echoSlot, Run: "true"}, slot: Slot{Index: 2, Count: 4}, want: "2 of 4\n"},
		{name: "setup_commands", task: config.TaskConfig{Run: "true"}, setup: []string{echoSlot}, slot: Slot{Index: 2, Count: 4}, want: "2 of 4\n"},
		{name: "nothing coordinates the run", task: config.TaskConfig{Run: echoSlot}, want: "0 of 1\n"},
		{name: "env uses the slot", task: config.TaskConfig{Run: `echo "$PORT"`}, slot: Slot{Index: 2, Count: 4}, want: "5402\n"},
	}
	conns := map[string]*host.Connection{
		"host":       host.NewLocalHostConnection("dev", config.Host{Local: true}),
		"bare local": createLocalConn(),
	}
	env := map[string]string{SlotVar: "9", SlotsVar: "9", "PORT": "540$RR_SLOT"}
	for connName, conn := range conns {
		for _, tt := range tests {
			t.Run(connName+"/"+tt.name, func(t *testing.T) {
				t.Setenv(SlotVar, "7")
				var stdout, stderr bytes.Buffer
				opts := &TaskExecOptions{SetupCommands: tt.setup, Slot: tt.slot}
				result, err := ExecuteTask(context.Background(), conn, &tt.task, nil, env, t.TempDir(), &stdout, &stderr, opts)
				require.NoError(t, err)
				require.Zero(t, result.ExitCode, stderr.String())
				assert.Equal(t, tt.want, stdout.String())
			})
		}
	}
	assert.Equal(t, "9", env[SlotVar], "the caller's env isn't changed")
}

// rr builds commands for whatever shell a host has.
func TestSlotExport_Shells(t *testing.T) {
	for _, shell := range taskShells(t) {
		t.Run(shell, func(t *testing.T) {
			h := &config.Host{Shell: shell + " -eu -c", Local: true, SetupCommands: []string{echoSlot}}
			stdout, stderr, code := runInShell(t, shell, Slot{Index: 1, Count: 3}.Export(BuildRemoteCommand(echoSlot, h)))
			require.Zero(t, code, stderr)
			assert.Equal(t, "1 of 3\n1 of 3\n", stdout)
		})
	}
}

// A bare local command isn't coordinated, whatever slot rr itself runs in.
func TestExecuteLocal_Slot(t *testing.T) {
	t.Setenv(SlotVar, "7")
	t.Setenv(SlotsVar, "8")
	var stdout, stderr bytes.Buffer
	code, err := ExecuteLocal(echoSlot, "", &stdout, &stderr)
	require.NoError(t, err)
	require.Zero(t, code, stderr.String())
	assert.Equal(t, "0 of 1\n", stdout.String())
}
