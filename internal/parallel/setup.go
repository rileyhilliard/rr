package parallel

import (
	"fmt"
	"slices"
)

// This file keeps track of which setup commands a host has run.

// setupResults remembers how each setup command a host ran ended, by the
// command and its environment. Later tasks get the first one's outcome, so
// none runs on a host where its setup failed.
type setupResults struct {
	byCommand map[string]error
}

// setupCommand is a setup command and the environment it runs with.
type setupCommand struct {
	command string
	env     map[string]string
}

func (c setupCommand) key() string { return fmt.Sprintf("%q %s", c.env, c.command) }

// setupsFor lists the setup a task needs, in order: the run's own, then the
// task's.
func setupsFor(runSetup string, task TaskInfo) []setupCommand {
	return slices.DeleteFunc([]setupCommand{{runSetup, nil}, {task.Setup, task.Env}}, func(c setupCommand) bool {
		return c.command == ""
	})
}

// needed reports whether ensure would run anything for task.
func (r *setupResults) needed(runSetup string, task TaskInfo) bool {
	for _, setup := range setupsFor(runSetup, task) {
		err, ran := r.byCommand[setup.key()]
		if !ran {
			return true
		}
		if err != nil {
			return false // it fails without running the rest
		}
	}
	return false
}

// ensure runs the setup a task needs. It skips the commands that ran before, and
// returns the first failure.
func (r *setupResults) ensure(runSetup string, task TaskInfo, run func(command string, env map[string]string) error) error {
	for _, setup := range setupsFor(runSetup, task) {
		err, ran := r.byCommand[setup.key()]
		if !ran {
			err = run(setup.command, setup.env)
			if r.byCommand == nil {
				r.byCommand = make(map[string]error)
			}
			r.byCommand[setup.key()] = err
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// setupError describes how a setup command failed, nil when it passed.
func setupError(exitCode int, err error, output string) error {
	switch {
	case err != nil:
		return fmt.Errorf("setup command failed: %w", err)
	case exitCode != 0:
		return fmt.Errorf("setup command failed with exit code %d: %s", exitCode, output)
	default:
		return nil
	}
}
