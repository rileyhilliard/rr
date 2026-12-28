package parallel

import "fmt"

// setupResults remembers how each setup command a host ran ended, by the
// command and its environment. Later tasks get the first one's outcome, so
// none runs on a host where its setup failed.
type setupResults struct {
	byCommand map[string]error
}

// ensure runs the setup a task needs, in order: the run's own, then the
// task's. It skips the ones that ran before, and returns the first failure.
func (r *setupResults) ensure(runSetup string, task TaskInfo, run func(command string, env map[string]string) error) error {
	for _, setup := range []struct {
		command string
		env     map[string]string
	}{
		{runSetup, nil},
		{task.Setup, task.Env},
	} {
		if setup.command == "" {
			continue
		}
		key := fmt.Sprintf("%q %s", setup.env, setup.command)
		err, ran := r.byCommand[key]
		if !ran {
			err = run(setup.command, setup.env)
			if r.byCommand == nil {
				r.byCommand = make(map[string]error)
			}
			r.byCommand[key] = err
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
