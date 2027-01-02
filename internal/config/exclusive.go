package config

import (
	"fmt"

	"github.com/rileyhilliard/rr/internal/errors"
)

// Which runs and subtasks need their host to themselves, from the `exclusive:`
// and `exclusive_with_args:` of the tasks involved.

// Subtask is one executable task of a parallel one.
type Subtask struct {
	Name string
	// Exclusive is whether it needs its host to itself: because it or one of its
	// dependencies does, or because a parallel task that it's part of does.
	Exclusive bool
	// ExclusiveWithArgs is whether it still does when args pick some of its tests.
	// Its dependencies don't count then: a subtask that gets args runs without them.
	ExclusiveWithArgs bool
}

// SplitSubtask is the task name by itself, as the one subtask that its shards
// come from.
func SplitSubtask(name string, task *TaskConfig) Subtask { return Subtask{Name: name}.within(task) }

// within adds what task says to what the groups around it say. The stricter one
// counts.
func (s Subtask) within(task *TaskConfig) Subtask {
	s.Exclusive = s.Exclusive || task.Exclusive
	s.ExclusiveWithArgs = s.ExclusiveWithArgs || task.exclusiveWithArgs()
	return s
}

// SharesWithArgs reports whether the task needs its host to itself except when
// args pick some of its tests.
func (t *TaskConfig) SharesWithArgs() bool { return t.Exclusive && !t.exclusiveWithArgs() }

func (t *TaskConfig) exclusiveWithArgs() bool {
	return t.Exclusive && (t.ExclusiveWithArgs == nil || *t.ExclusiveWithArgs)
}

// ArgsPickTests reports whether a run with args is a part of the task's suite,
// which is small enough not to be split and to share a host. rr can't tell a path
// from any other argument, so the task says so with shard_with_args when its args
// are no selection. shards is what --shards said, 0 without it: 1 runs even such
// a task whole, for a few tests.
func (t *TaskConfig) ArgsPickTests(args []string, shards int) bool {
	return len(args) > 0 && (!t.ShardWithArgs || shards == 1)
}

// validateExclusive checks that exclusive_with_args has something to change.
func validateExclusive(name string, task *TaskConfig) error {
	if task.ExclusiveWithArgs == nil || task.Exclusive {
		return nil
	}
	return errors.New(errors.ErrConfig, fmt.Sprintf("task '%s' has exclusive_with_args but isn't exclusive", name),
		"Add exclusive: true, or remove exclusive_with_args.")
}

// RunIsExclusive reports whether a run of the named task needs the host to
// itself. The dependencies run under the same lock as the task, so one that's
// exclusive, however deep, makes the whole run exclusive. A name that isn't a
// task is never exclusive.
func RunIsExclusive(tasks map[string]TaskConfig, name string) bool {
	return PartialRunIsExclusive(tasks, name, func(string) bool { return true })
}

// PartialRunIsExclusive is RunIsExclusive for a run that leaves out some of the
// dependencies. runs reports whether it gets to a task. One without a command of
// its own counts when a dependency of it does.
func PartialRunIsExclusive(tasks map[string]TaskConfig, name string, runs func(name string) bool) bool {
	exclusive := false
	counted := make(map[string]bool) // whether the tasks seen so far count
	var visit func(name string) bool
	visit = func(name string) bool {
		if counts, seen := counted[name]; seen {
			return counts
		}
		task := tasks[name]
		onlyGroups := task.Run == "" && len(task.Steps) == 0
		counts := runs(name)
		counted[name] = counts // before its dependencies, or a cycle has no end
		for _, dep := range task.Depends {
			for _, member := range append([]string{dep.Task}, dep.Parallel...) {
				if visit(member) && onlyGroups {
					counts = true
				}
			}
		}
		counted[name] = counts
		exclusive = exclusive || counts && task.Exclusive
		return counts
	}
	visit(name)
	return exclusive
}
