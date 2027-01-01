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
	seen := make(map[string]bool)
	var check func(name string) bool
	check = func(name string) bool {
		if seen[name] {
			return false
		}
		seen[name] = true
		task := tasks[name]
		if task.Exclusive {
			return true
		}
		for _, dep := range task.Depends {
			if dep.Task != "" && check(dep.Task) {
				return true
			}
			for _, member := range dep.Parallel {
				if check(member) {
					return true
				}
			}
		}
		return false
	}
	return check(name)
}
