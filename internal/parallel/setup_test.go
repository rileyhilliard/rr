package parallel

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSetupResults(t *testing.T) {
	broken := errors.New("broken")
	var ran []string
	var results setupResults
	ensure := func(runSetup string, task TaskInfo) error {
		return results.ensure(runSetup, task, func(command string, env map[string]string) error {
			ran = append(ran, command+env["TIER"])
			if command == "fail" {
				return broken
			}
			return nil
		})
	}

	shard := TaskInfo{Setup: "install", Env: map[string]string{"TIER": "-a"}}
	assert.NoError(t, ensure("group", shard))
	assert.NoError(t, ensure("group", shard), "the next shard finds it done")
	assert.NoError(t, ensure("group", TaskInfo{Setup: "install", Env: map[string]string{"TIER": "-b"}}))
	assert.NoError(t, ensure("group", TaskInfo{}))
	assert.ErrorIs(t, ensure("group", TaskInfo{Setup: "fail"}), broken)
	assert.ErrorIs(t, ensure("group", TaskInfo{Setup: "fail"}), broken, "a failure is remembered")
	assert.NoError(t, ensure("group", shard), "another task's failed setup is its own")

	assert.Equal(t, []string{"group", "install-a", "install-b", "fail"}, ran)
}

// A setup that would run has to wait for the host's other subtasks.
func TestSetupResults_Needed(t *testing.T) {
	var results setupResults
	task := TaskInfo{Setup: "install"}
	assert.False(t, results.needed("", TaskInfo{}), "no setup at all")
	assert.True(t, results.needed("group", task))

	run := func(err error) func(string, map[string]string) error {
		return func(string, map[string]string) error { return err }
	}
	assert.NoError(t, results.ensure("group", TaskInfo{}, run(nil)))
	assert.False(t, results.needed("group", TaskInfo{}))
	assert.True(t, results.needed("group", task), "the task's own is still to run")
	assert.NoError(t, results.ensure("group", task, run(nil)))
	assert.False(t, results.needed("group", task))

	var failed setupResults
	assert.Error(t, failed.ensure("group", TaskInfo{}, run(errors.New("broken"))))
	assert.False(t, failed.needed("group", task), "it fails before its own setup")
}
