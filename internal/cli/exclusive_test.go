package cli

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
)

// exclusiveArgs is what a command line with args leaves in its --exclusive flag.
func exclusiveArgs(t *testing.T, args ...string) *bool {
	t.Helper()
	var exclusive *bool
	cmd := &cobra.Command{Use: "t", Run: func(*cobra.Command, []string) {}}
	addExclusiveFlag(cmd, &exclusive)
	cmd.SetArgs(args)
	require.NoError(t, cmd.Execute())
	return exclusive
}

const exclusiveTasks = `version: 1
hosts: [dev]
lock: {enabled: false}
tasks:
  plain: {run: "true"}
  bench: {run: "true", exclusive: true}
  chain: {run: "true", depends: [plain, {parallel: [plain, inner]}]}
  bench-first: {run: "true", depends: [bench, plain]}
  inner: {depends: [{parallel: [bench]}]}
  sharded: {run: echo, shards: 2}
  heavy-shards: {run: echo, shards: 2, exclusive: true}
  all: {parallel: [plain, bench, sharded, heavy]}
  heavy: {parallel: [plain, sharded], exclusive: true}
`

// inExclusiveProject moves the test into a project with exclusiveTasks.
func inExclusiveProject(t *testing.T) {
	t.Helper()
	withStructuredOutput(t)
	writeGlobalConfig(t, "version: 1\nhosts:\n  dev:\n    local: true\n    slots: 4\n")
	inProject(t, exclusiveTasks)
}

func TestSetupWorkflow_Exclusive(t *testing.T) {
	tests := []struct {
		name     string
		task     string // empty for rr run
		skipDeps bool
		from     string
		args     []string
		want     bool
	}{
		{name: "rr run shares"},
		{name: "rr run --exclusive", args: []string{"--exclusive"}, want: true},
		{name: "a task that says nothing", task: "plain"},
		{name: "an exclusive task", task: "bench", want: true},
		{name: "--exclusive on a shared task", task: "plain", args: []string{"--exclusive"}, want: true},
		{name: "--exclusive=false on an exclusive task", task: "bench", args: []string{"--exclusive=false"}},
		{name: "an exclusive task deep in the dependencies", task: "chain", want: true},
		{name: "--exclusive=false with one there", task: "chain", args: []string{"--exclusive=false"}},
		{name: "--skip-deps leaves it out", task: "chain", skipDeps: true},
		{name: "--from leaves it out", task: "bench-first", from: "plain"},
		{name: "--from starts with it", task: "bench-first", from: "bench", want: true},
		{name: "--from starts before it", task: "chain", from: "plain", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inExclusiveProject(t)
			var wf *WorkflowContext
			var err error
			_, stderr := runCaptured(t, func() {
				wf, err = SetupWorkflow(WorkflowOptions{TaskName: tt.task, SkipDeps: tt.skipDeps, From: tt.from, Exclusive: exclusiveArgs(t, tt.args...)})
			})
			require.NoError(t, err, stderr)
			defer wf.Close()
			assert.Equal(t, tt.want, wf.exclusive)
		})
	}
}

func TestPlanSubtasks_Exclusive(t *testing.T) {
	tests := []struct {
		name string
		opts ParallelTaskOptions
		args []string
		want map[string][]bool // by subtask name, in order
	}{
		{
			name: "each subtask's own, and its parent's",
			opts: ParallelTaskOptions{TaskName: "all"},
			want: map[string][]bool{"plain": {false, true}, "bench": {true}, "sharded-1-of-2": {false, true}, "sharded-2-of-2": {false, true}},
		},
		{
			name: "--exclusive",
			opts: ParallelTaskOptions{TaskName: "all"},
			args: []string{"--exclusive"},
			want: map[string][]bool{"plain": {true, true}, "bench": {true}, "sharded-1-of-2": {true, true}, "sharded-2-of-2": {true, true}},
		},
		{
			name: "--exclusive=false",
			opts: ParallelTaskOptions{TaskName: "all"},
			args: []string{"--exclusive=false"},
			want: map[string][]bool{"plain": {false, false}, "bench": {false}, "sharded-1-of-2": {false, false}, "sharded-2-of-2": {false, false}},
		},
		{
			name: "shards of a shared task",
			opts: ParallelTaskOptions{TaskName: "sharded", Shards: 2},
			want: map[string][]bool{"sharded-1-of-2": {false}, "sharded-2-of-2": {false}},
		},
		{
			name: "shards of an exclusive task",
			opts: ParallelTaskOptions{TaskName: "heavy-shards", Shards: 2},
			want: map[string][]bool{"heavy-shards-1-of-2": {true}, "heavy-shards-2-of-2": {true}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inExclusiveProject(t)
			resolved, target, err := loadRunConfig(false, "", "", nil)
			require.NoError(t, err)
			tt.opts.Exclusive = exclusiveArgs(t, tt.args...)

			_, _, plan, err := planSubtasks(resolved, target, &tt.opts)
			require.NoError(t, err)
			got := map[string][]bool{}
			for _, task := range plan.tasks {
				got[task.Name] = append(got[task.Name], task.Exclusive)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// Every command that runs something takes the flag, and only with a boolean.
func TestExclusiveFlag_OnEveryRunCommand(t *testing.T) {
	commands := map[string]*cobra.Command{
		"run":      runCmd,
		"exec":     execCmd,
		"task":     createTaskCommand("t", config.TaskConfig{Run: "true"}),
		"sharded":  createTaskCommand("t", config.TaskConfig{Run: "true", Shards: 2}),
		"parallel": createTaskCommand("t", config.TaskConfig{Parallel: []string{"a"}}),
	}
	for name, cmd := range commands {
		flag := cmd.Flags().Lookup("exclusive")
		if assert.NotNil(t, flag, name) {
			assert.Error(t, flag.Value.Set("maybe"), name)
		}
	}
}

// Shards that write a file each pull their own, and a subtask that isn't split
// pulls what its command wrote.
func TestSubtasks_PullTheirOwnShard(t *testing.T) {
	pull := []config.PullItem{{Src: "report-{shard}.xml", Dest: "of-{shards}"}}
	proj := &config.Config{Tasks: map[string]config.TaskConfig{"unit": {Run: "echo {shard}", Shards: 2, Pull: pull}}}
	parent := &config.TaskConfig{Parallel: []string{"unit"}}

	split, err := buildSubtaskInfos(proj, parent, []string{"unit"}, nil, shardPolicy{})
	require.NoError(t, err)
	require.Len(t, split, 2)
	assert.Equal(t, []config.PullItem{{Src: "report-1.xml", Dest: "of-2"}}, split[0].Pull)
	assert.Equal(t, []config.PullItem{{Src: "report-2.xml", Dest: "of-2"}}, split[1].Pull)

	whole, err := buildSubtaskInfos(proj, parent, []string{"unit"}, nil, shardPolicy{whole: true})
	require.NoError(t, err)
	require.Len(t, whole, 1)
	assert.Equal(t, []config.PullItem{{Src: "report-1.xml", Dest: "of-1"}}, whole[0].Pull)
}
