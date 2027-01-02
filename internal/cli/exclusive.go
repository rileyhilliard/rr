package cli

// Whether a run or a subtask takes its host exclusively: --exclusive decides
// when it was passed, and the tasks' `exclusive:` otherwise. It only matters on
// hosts with more than one slot.

import (
	"slices"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/deps"
)

// addExclusiveFlag gives cmd --exclusive. *exclusive stays nil when the flag
// isn't passed, so that --exclusive=false can override the config.
func addExclusiveFlag(cmd *cobra.Command, exclusive **bool) {
	cmd.Flags().BoolFunc("exclusive", "wait for a host nobody uses and keep other runs off it (=false overrides the task's config)",
		func(value string) error {
			on, err := strconv.ParseBool(value)
			if err != nil {
				return err
			}
			*exclusive = &on
			return nil
		})
}

// exclusiveHelp says in a task's --help that its run needs the host to itself,
// or is empty when it doesn't.
func exclusiveHelp(tasks map[string]config.TaskConfig, name string) string {
	switch {
	case sharesWithArgs(tasks, name) && len(tasks[name].Parallel) > 0:
		return "\nExclusive without arguments: each subtask waits for a host nobody uses and keeps other runs off it. With arguments, some or all of them share a host. --exclusive and --exclusive=false override that.\n"
	case sharesWithArgs(tasks, name):
		return "\nExclusive without arguments: waits for a host nobody uses and keeps other runs off it. With arguments it shares the host. --exclusive and --exclusive=false override that.\n"
	case tasks[name].Exclusive:
		return "\nExclusive: waits for a host nobody uses and keeps other runs off it. --exclusive=false overrides that.\n"
	case !config.RunIsExclusive(tasks, name) && takesWholeHost(tasks, name):
		return "\nExclusive, because every subtask is: each waits for a host nobody uses and keeps other runs off it. --exclusive=false overrides that.\n"
	case takesWholeHost(tasks, name):
		return "\nExclusive, because a dependency is: waits for a host nobody uses and keeps other runs off it. --exclusive=false overrides that.\n"
	}
	return ""
}

// takesWholeHost reports whether nothing else runs on a host beside the named task:
// it or a dependency is exclusive, or each of its subtasks.
func takesWholeHost(tasks map[string]config.TaskConfig, name string) bool {
	if config.RunIsExclusive(tasks, name) {
		return true
	}
	task := tasks[name]
	if !config.IsParallelTask(&task) {
		return false
	}
	subtasks, err := config.FlattenSubtasks(name, tasks)
	return err == nil && !slices.ContainsFunc(subtasks, func(s config.Subtask) bool { return !s.Exclusive })
}

// sharesWithArgs reports whether the named task takes the whole host only without
// args, for what rr says about it. A task whose args never get to its command, or
// don't pick tests, always takes it. So does a parallel one when that goes for all
// its subtasks.
func sharesWithArgs(tasks map[string]config.TaskConfig, name string) bool {
	task := tasks[name]
	if !takesWholeHost(tasks, name) || !config.TakesArgs(name, tasks) {
		return false
	}
	if !config.IsParallelTask(&task) {
		return task.SharesWithArgs() && !task.ShardWithArgs
	}
	subtasks, err := config.FlattenSubtasks(name, tasks)
	return err == nil && slices.ContainsFunc(subtasks, func(s config.Subtask) bool {
		return !s.ExclusiveWithArgs && !tasks[s.Name].ShardWithArgs
	})
}

// exclusiveFor is --exclusive for a run of task with args, which flag wasn't
// passed for when it's nil. A run that shares because of its args is like one with
// --exclusive=false. shards is what --shards said.
func exclusiveFor(flag *bool, task *config.TaskConfig, args []string, shards int, skipDeps bool) *bool {
	ignoresArgs := config.HasDependencies(task) && !skipDeps
	if flag != nil || ignoresArgs || !task.SharesWithArgs() || !task.ArgsPickTests(args, shards) {
		return flag
	}
	shares := false
	return &shares
}

// exclusiveOr is what --exclusive said, or configured when it wasn't passed.
func exclusiveOr(flag *bool, configured bool) bool {
	if flag != nil {
		return *flag
	}
	return configured
}

// needsWholeHost reports whether the run takes its host exclusively. What a
// dependency needs doesn't count when --skip-deps or --from leaves it out. The
// error is that of a --from that isn't in the task's dependency chain.
func (o WorkflowOptions) needsWholeHost(project *config.Config) (bool, error) {
	switch {
	case o.Exclusive != nil:
		return *o.Exclusive, nil
	case project == nil:
		return false, nil
	}
	task := project.Tasks[o.TaskName]
	switch {
	case o.SkipDeps:
		return task.Exclusive, nil
	case o.From == "" || !config.HasDependencies(&task):
		return config.RunIsExclusive(project.Tasks, o.TaskName), nil
	}
	plan, err := deps.NewResolver(project.Tasks).Resolve(o.TaskName, deps.ResolveOptions{From: o.From})
	if err != nil {
		return false, err
	}
	runs := func(name string) bool {
		return slices.ContainsFunc(plan.Stages, func(s deps.Stage) bool { return slices.Contains(s.Tasks, name) })
	}
	return config.PartialRunIsExclusive(project.Tasks, o.TaskName, runs), nil
}
