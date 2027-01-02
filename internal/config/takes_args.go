package config

import (
	"slices"

	"github.com/rileyhilliard/rr/internal/util"
)

// TakesArgs reports whether 'rr <task> <args>' passes the args on.
func TakesArgs(name string, tasks map[string]TaskConfig) bool {
	task := tasks[name]
	if !IsParallelTask(&task) {
		// A run with dependencies ignores its args.
		return acceptsArgs(&task) && !HasDependencies(&task)
	}
	if !task.ForwardArgs {
		return false
	}
	subtasks, err := FlattenParallelTasks(name, tasks)
	if err != nil {
		return false
	}
	return !slices.ContainsFunc(subtasks, func(subtask string) bool {
		task := tasks[subtask]
		return !acceptsArgs(&task)
	})
}

// acceptsArgs reports whether a task's own command has a place for args.
func acceptsArgs(task *TaskConfig) bool {
	if task.Run == "" {
		return false
	}
	_, hasPlace := ExpandArgs(task.Run, nil)
	return hasPlace || !util.IsCompoundCommand(task.Run)
}
