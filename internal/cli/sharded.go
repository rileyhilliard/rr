package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/parallel"
	"github.com/rileyhilliard/rr/internal/require"
)

// A task with `shards: N` runs two ways. With no args it's the whole suite,
// so it fans out: N subtasks through the parallel orchestrator. With args
// it's a filtered run, one command on one host, like any other task.

// fanOutFlags are the flags a sharded task has on top of a plain task's.
// They only mean something when it fans out.
type fanOutFlags struct {
	shards      int
	stream      bool
	failFast    bool
	maxParallel int
	noLogs      bool
	dryRun      bool
}

// fanOutOnlyFlags names every fan-out flag except --shards.
var fanOutOnlyFlags = []string{"stream", "fail-fast", "max-parallel", "no-logs", "dry-run"}

// singleRunOnlyFlags names the plain task flags a fan-out can't honor.
var singleRunOnlyFlags = []string{"tail", "tty"}

func (f *fanOutFlags) register(cmd *cobra.Command, configured int) {
	cmd.Flags().IntVar(&f.shards, "shards", 0,
		fmt.Sprintf("split the run into N shards, with or without args; 1 runs it whole on one host (default %d without args)", configured))
	cmd.Flags().BoolVar(&f.stream, "stream", false, "show real-time interleaved output of the shards")
	cmd.Flags().BoolVar(&f.failFast, "fail-fast", false, "stop on first shard failure")
	cmd.Flags().IntVar(&f.maxParallel, "max-parallel", 0, "limit how many shards run at once (0 = unlimited)")
	cmd.Flags().BoolVar(&f.noLogs, "no-logs", false, "don't save shard output to log files")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "show the shards without running them")
}

// shardedRun is one invocation of a sharded task.
type shardedRun struct {
	name         string
	task         *config.TaskConfig
	args         []string
	host, tag    string
	probeTimeout string
	local        bool
	repeat       int
	flags        fanOutFlags
}

// fanOutShards decides how many shards this run splits into: 0 for one plain
// run. It fails when a flag was passed that the run it picked can't honor.
func (r *shardedRun) fanOutShards(changed func(flag string) bool) (int, error) {
	if r.flags.shards < 0 {
		return 0, errors.New(errors.ErrConfig,
			fmt.Sprintf("--shards is %d, but it needs to be 1 or more", r.flags.shards),
			"Use --shards 1 to run the task whole on one host.")
	}

	shards := r.flags.shards
	if shards == 0 && len(r.args) == 0 {
		shards = r.task.Shards
	}
	if r.local || r.repeat > 1 || shards == 1 {
		shards = 0
	}

	if shards == 0 {
		if flag := firstChanged(changed, fanOutOnlyFlags); flag != "" {
			return 0, errors.New(errors.ErrConfig,
				fmt.Sprintf("--%s only applies when '%s' is split into shards, and this run isn't", flag, r.name),
				fmt.Sprintf("Drop --%s, or add --shards N to split this run (without --local, --repeat or --shards 1).", flag))
		}
		return 0, nil
	}
	if flag := firstChanged(changed, singleRunOnlyFlags); flag != "" {
		return 0, errors.New(errors.ErrConfig,
			fmt.Sprintf("--%s works on a single run, and '%s' is about to run as %d shards", flag, r.name, shards),
			fmt.Sprintf("Drop --%s, or add --shards 1 to run it whole on one host.", flag))
	}
	return shards, nil
}

func firstChanged(changed func(string) bool, flags []string) string {
	for _, f := range flags {
		if changed(f) {
			return f
		}
	}
	return ""
}

// fanOut runs the task as shards over the hosts.
func (r *shardedRun) fanOut(shards int) (int, error) {
	probeTimeout, err := ParseProbeTimeout(r.probeTimeout)
	if err != nil {
		return 1, err
	}
	return RunParallelTask(ParallelTaskOptions{
		TaskName:     r.name,
		Args:         r.args,
		Host:         r.host,
		Tag:          r.tag,
		ProbeTimeout: probeTimeout,
		Shards:       shards,
		Stream:       r.flags.stream,
		Quiet:        Quiet(),
		FailFast:     r.flags.failFast,
		MaxParallel:  r.flags.maxParallel,
		NoLogs:       r.flags.noLogs,
		DryRun:       r.flags.dryRun,
	})
}

// shardPolicy decides how many ways a run splits each sharded subtask.
type shardPolicy struct {
	override int  // --shards N: split every subtask this many ways (0 = as configured)
	whole    bool // one machine runs everything, so shards would only take turns
}

// shardsFor returns the number of shards for a subtask, 0 for one command. A
// subtask with args forwarded to it is a filtered run and stays whole.
func (p shardPolicy) shardsFor(task *config.TaskConfig, args []string) int {
	if p.override > 0 {
		return p.override
	}
	if p.whole || !config.IsShardedTask(task) || len(args) > 0 {
		return 0
	}
	return task.Shards
}

// shardGroup is the parallel task a sharded task fans out as. Its shards
// carry the task's own hosts, env, timeout and pull.
func shardGroup(name string, task *config.TaskConfig) *config.TaskConfig {
	return &config.TaskConfig{
		Parallel:    []string{name},
		ForwardArgs: true,
		FailFast:    task.FailFast,
		MaxParallel: task.MaxParallel,
	}
}

// shardInfos builds the subtasks for one sharded task, numbered from index.
func shardInfos(name string, task *config.TaskConfig, shards int, args []string, index int) ([]parallel.TaskInfo, error) {
	infos := make([]parallel.TaskInfo, 0, shards)
	for shard := 1; shard <= shards; shard++ {
		cmd, err := exec.ApplyTaskArgs(config.ShardRun(task.Run, shard, shards), args)
		if err != nil {
			return nil, err
		}
		infos = append(infos, parallel.TaskInfo{
			Name:         config.ShardTaskName(name, shard, shards),
			Index:        index + shard - 1,
			Command:      cmd,
			Env:          task.Env,
			AllowedHosts: task.Hosts,
			Pull:         task.Pull,
			Require:      task.Require,
			Timeout:      taskTimeout(task),
		})
	}
	return infos, nil
}

// runWholeLocally runs a sharded task on this machine as one command: there's
// one machine, so shards would only take turns on it.
func runWholeLocally(project *config.Config, opts ParallelTaskOptions) (int, error) {
	if !opts.DryRun {
		return singleRunInstead(opts)
	}
	task, err := config.GetTask(project, opts.TaskName)
	if err != nil {
		return 1, err
	}
	cmd, err := effectiveTaskCommand(task, opts.Args)
	if err != nil {
		return 1, err
	}
	fmt.Printf("Dry run for task: %s\n\nRuns whole on this machine:\n  $ %s\n", opts.TaskName, cmd)
	return 0, nil
}

// singleRunInstead runs a sharded task whole when its fan-out has no host to
// go to. A plain run applies local_fallback and reports a failed connection
// with its own advice, and a fan-out does neither.
func singleRunInstead(opts ParallelTaskOptions) (int, error) {
	return RunTask(TaskOptions{
		TaskName:     opts.TaskName,
		Args:         opts.Args,
		Host:         opts.Host,
		Tag:          opts.Tag,
		ProbeTimeout: opts.ProbeTimeout,
		Quiet:        Quiet(),
		Local:        opts.Local,
	})
}

// noHostReached reports whether every subtask failed because no host could be
// connected to, so nothing ran anywhere. A host that answered but was busy or
// missing a tool counts as reached.
func noHostReached(result *parallel.Result) bool {
	for i := range result.TaskResults {
		tr := &result.TaskResults[i]
		if tr.Host != parallel.NoHost || errors.IsCode(tr.Error, errors.ErrLock) ||
			errors.IsCode(tr.Error, errors.ErrDependency) || errors.IsCode(tr.Error, errors.ErrInterrupted) {
			return false
		}
	}
	return len(result.TaskResults) > 0
}

// checkTaskTools returns a parallel.Config.CheckTask that fails when the host
// misses a tool the project, the host or the task requires, as a plain run of
// the task would.
func checkTaskTools(resolved *config.ResolvedConfig) func(*host.Connection, parallel.TaskInfo) error {
	return func(conn *host.Connection, task parallel.TaskInfo) error {
		reqs := require.Merge(resolved.Project.Require, conn.Host.Require, task.Require)
		if len(reqs) == 0 {
			return nil
		}
		results, err := require.CheckAll(conn.Client, &conn.Host, reqs, require.GlobalCache(), conn.Name)
		if err != nil {
			return err
		}
		if missing := require.FilterMissing(results); len(missing) > 0 {
			return missingRequirementsError(require.FormatMissing(missing)+" on "+conn.Name, task.Name)
		}
		return nil
	}
}

// shardedHelp explains the two ways to run a sharded task in its --help.
func shardedHelp(name string, task *config.TaskConfig) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Command: %s\n", task.Run)
	fmt.Fprintf(&b, "\nWith no arguments, the whole suite runs as %d shards over the available hosts:\n", task.Shards)
	fmt.Fprintf(&b, "  rr %s  =>  %s, ...\n", name, plainRun(config.ShardRun(task.Run, 1, task.Shards)))
	fmt.Fprintf(&b, "\nWith arguments it runs once, on one host. Use this for the tests you're working on:\n")
	fmt.Fprintf(&b, "  rr %s <path or filter>\n", name)
	fmt.Fprintf(&b, "\n--shards N splits a run with arguments too, and --shards 1 runs everything on one host.\n")
	return b.String()
}

// plainRun is a run command as it reads with no args.
func plainRun(run string) string {
	cmd, _ := config.ExpandArgs(run, nil)
	return cmd
}

// probeTimeoutOr returns the timeout for connecting to a host in a fan-out.
func probeTimeoutOr(flag time.Duration, resolved *config.ResolvedConfig) time.Duration {
	if flag > 0 {
		return flag
	}
	return resolved.Global.Defaults.ProbeTimeout
}
