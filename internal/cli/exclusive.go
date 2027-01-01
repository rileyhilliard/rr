package cli

// Whether a run or a subtask takes its host exclusively: --exclusive decides
// when it was passed, and the tasks' `exclusive:` otherwise. It only matters on
// hosts with more than one slot.

import (
	"strconv"

	"github.com/spf13/cobra"

	"github.com/rileyhilliard/rr/internal/config"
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

// exclusiveOr is what --exclusive said, or configured when it wasn't passed.
func exclusiveOr(flag *bool, configured bool) bool {
	if flag != nil {
		return *flag
	}
	return configured
}

// needsWholeHost reports whether the run takes its host exclusively. With
// --skip-deps the dependencies don't run, so what they need doesn't count.
func (o WorkflowOptions) needsWholeHost(project *config.Config) bool {
	if project == nil {
		return exclusiveOr(o.Exclusive, false)
	}
	if o.SkipDeps {
		return exclusiveOr(o.Exclusive, project.Tasks[o.TaskName].Exclusive)
	}
	return exclusiveOr(o.Exclusive, config.RunIsExclusive(project.Tasks, o.TaskName))
}
