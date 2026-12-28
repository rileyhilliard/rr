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
