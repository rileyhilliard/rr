package config

// Which runs and subtasks need their host to themselves, from the `exclusive:`
// of the tasks involved.

// Subtask is one executable task of a parallel one.
type Subtask struct {
	Name string
	// Exclusive is whether it needs its host to itself: because it or one of its
	// dependencies does, or because a parallel task that it's part of does.
	Exclusive bool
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
