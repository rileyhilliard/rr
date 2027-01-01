//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runOnSlots runs the sharded task "suite" on this machine with the given config
// for its host, and returns the events and the directory it pulled into.
func runOnSlots(t *testing.T, slots, pull string) (events []PhaseEvent, projectDir string) {
	t.Helper()
	withStructuredOutput(t)
	projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
	t.Chdir(projectDir)
	global := filepath.Join(os.Getenv("HOME"), ".rr", "config.yaml")
	config, err := os.ReadFile(global)
	require.NoError(t, err)
	withSlots := strings.Replace(string(config), "    local: true\n", "    local: true\n"+slots, 1)
	require.NoError(t, os.WriteFile(global, []byte(withSlots), 0o644))
	// Each shard waits for the other one, if they can run together.
	project := `version: 1
hosts: [dev]
lock: {timeout: 1m, dir: ` + lockCfg.Dir + `}
tasks:
  suite:
    shards: 2
    run: |
      echo "$RR_SLOT/$RR_SLOTS" > report-{shard}.txt; touch started-{shard}; i=0; until [ -e started-1 ] && [ -e started-2 ] || [ $i -gt 15 ]; do sleep 0.1; i=$((i+1)); done; [ "$RR_SLOTS" = 1 ] || exit 3
    pull: [{src: "` + pull + `", dest: out}]
`
	require.NoError(t, os.WriteFile(filepath.Join(projectDir, ".rr.yaml"), []byte(project), 0o644))

	_, stderr := runCaptured(t, func() {
		_, err = RunParallelTask(ParallelTaskOptions{TaskName: "suite", Shards: 2, NoLogs: true})
	})
	require.NoError(t, err, stderr)
	return parseEvents(t, stderr), projectDir
}

// slotsOf lists the slot each of entries names, lowest first, and checks they
// all say the host has two.
func slotsOf(t *testing.T, entries []map[string]any) []float64 {
	t.Helper()
	found := map[float64]bool{}
	for _, entry := range entries {
		slot, ok := entry["slot"].(float64)
		require.True(t, ok, "no slot in %v", entry)
		assert.EqualValues(t, 2, entry["slots"])
		found[slot] = true
	}
	var slots []float64
	for _, slot := range []float64{0, 1} {
		if found[slot] {
			slots = append(slots, slot)
		}
	}
	return slots
}

// The shards fail on purpose when they share the host, so that every place that
// reports a subtask has its slot.
func TestRunParallelTask_ReportsTheSlotOfEachSubtask(t *testing.T) {
	events, _ := runOnSlots(t, "    slots: 2\n", "report-{shard}.txt")

	var failed []map[string]any
	for _, ev := range eventsWith(events, "exec", "failed") {
		failed = append(failed, ev.Details)
	}
	details := resultEvent(t, events).Details
	asMaps := func(list any) (entries []map[string]any) {
		for _, entry := range list.([]any) {
			entries = append(entries, entry.(map[string]any))
		}
		return entries
	}
	assert.Equal(t, []float64{0, 1}, slotsOf(t, failed), "the subtask events")
	assert.Equal(t, []float64{0, 1}, slotsOf(t, asMaps(details["failures"])), "the failures")
	assert.Equal(t, []float64{0, 1}, slotsOf(t, asMaps(details["timing"].(map[string]any)["tasks"])), "the timing of each subtask")
	assert.Empty(t, eventsWith(events, "pull", "warn"), "each shard has its own file")
}

// A host with one slot has nothing to say about it.
func TestRunParallelTask_NoSlotsInTheOutputOfAOneSlotHost(t *testing.T) {
	events, _ := runOnSlots(t, "", "report-{shard}.txt")
	assert.Equal(t, "success", resultEvent(t, events).Status)
	for _, ev := range events {
		assert.NotContains(t, ev.Details, "slot")
	}
	timing := resultEvent(t, events).Details["timing"].(map[string]any)["tasks"].([]any)
	assert.NotContains(t, timing[0], "slot")
}

func TestRunParallelTask_WarnsWhenPullsKeepShardsApart(t *testing.T) {
	events, projectDir := runOnSlots(t, "    slots: 2\n", "report-*.txt")
	warnings := eventsWith(events, "pull", "warn")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Details["task"], "suite")
	assert.Contains(t, warnings[0].Details["message"], "{shard}")
	pulled, err := filepath.Glob(filepath.Join(projectDir, "out", "*", "report-*.txt"))
	require.NoError(t, err)
	assert.NotEmpty(t, pulled)
}
