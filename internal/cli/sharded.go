package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/parallel"
	"github.com/rileyhilliard/rr/internal/require"
)

// A task with `shards: N` runs as N subtasks through the parallel orchestrator.
// Arguments usually select a few tests, so the run stays whole unless the
// task sets shard_with_args or the caller requests a split with --shards.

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

// fanOutOnlyFlags names the fan-out flags a single run can't honor.
var fanOutOnlyFlags = []string{"stream", "fail-fast", "max-parallel", "no-logs"}

// singleRunOnlyFlags names the plain task flags a fan-out can't honor.
var singleRunOnlyFlags = []string{"tail", "tty"}

func (f *fanOutFlags) register(cmd *cobra.Command, configured int) {
	cmd.Flags().IntVar(&f.shards, "shards", 0,
		fmt.Sprintf("split the run into N shards, with or without args; 1 runs it whole on one host (configured split: %d)", configured))
	cmd.Flags().BoolVar(&f.stream, "stream", false, "show real-time interleaved output of the shards")
	cmd.Flags().BoolVar(&f.failFast, "fail-fast", false, "stop on first shard failure")
	cmd.Flags().IntVar(&f.maxParallel, "max-parallel", 0, "limit how many shards run at once (0 = unlimited)")
	cmd.Flags().BoolVar(&f.noLogs, "no-logs", false, "don't save shard output to log files")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "show the commands without running them")
}

// shardedRun is one invocation of a sharded task.
type shardedRun struct {
	name         string
	task         *config.TaskConfig
	args         []string
	host, tag    string
	exclude      []string
	probeTimeout string
	local        bool
	repeat       int
	exclusive    *bool // --exclusive, nil when it wasn't passed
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

	policy := shardPolicy{override: r.flags.shards, whole: r.local || r.repeat > 1}
	shards := policy.shardsFor(r.task, r.args)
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
		Exclude:      r.exclude,
		ProbeTimeout: probeTimeout,
		Shards:       shards,
		Stream:       r.flags.stream,
		Quiet:        Quiet(),
		FailFast:     r.flags.failFast,
		MaxParallel:  r.flags.maxParallel,
		NoLogs:       r.flags.noLogs,
		DryRun:       r.flags.dryRun,
		Exclusive:    r.exclusive,
	})
}

// shardPolicy decides how many ways a run splits each sharded subtask.
type shardPolicy struct {
	override int  // --shards N: split every subtask this many ways (0 = as configured)
	whole    bool // local runs and repeats keep each command whole
}

// shardsFor returns the shard count, or 0 for one command. Direct and
// forwarded arguments keep a run whole unless shard_with_args or --shards
// requests a split.
func (p shardPolicy) shardsFor(task *config.TaskConfig, args []string) int {
	if p.whole || p.override == 1 {
		return 0
	}
	if p.override > 0 {
		return p.override
	}
	if !config.IsShardedTask(task) || (len(args) > 0 && !task.ShardWithArgs) {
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
			Setup:        task.Setup,
			AllowedHosts: task.Hosts,
			Pull:         config.ShardPull(task.Pull, shard, shards),
			Require:      task.Require,
			Timeout:      taskTimeout(task),
		})
	}
	return infos, nil
}

// printWholeRun shows the command of a run that isn't split, for --dry-run.
func (r *shardedRun) printWholeRun() error {
	where := "Runs once, on one host:"
	var hosts []string
	if len(r.exclude) > 0 {
		var err error
		if hosts, err = r.hostsAfterExclusion(); err != nil {
			return err
		}
	}
	switch {
	case r.repeat > 1:
		where = fmt.Sprintf("Runs %d times, over the available hosts:", r.repeat)
	case r.local:
		where = "Runs whole on this machine:"
	case r.flags.shards == 0 && len(r.args) > 0:
		_, target, err := loadRunConfig(false, r.host, r.tag, r.exclude)
		if err != nil {
			return err
		}
		if !target.local {
			where = fmt.Sprintf("Runs once, on one host, because arguments usually select a few tests. Add --shards %d to split it, or set shard_with_args: true on the task.", r.task.Shards)
		}
	}
	return printWholeDryRun(r.name, where, r.task, r.args, hosts, r.exclude, exclusiveOr(r.exclusive, r.task.Exclusive))
}

// hostsAfterExclusion returns the hosts a whole run may use, or the error the
// run itself would end with.
func (r *shardedRun) hostsAfterExclusion() ([]string, error) {
	opts := ParallelTaskOptions{Host: r.host, Tag: r.tag, Exclude: r.exclude}
	resolved, target, err := loadRunConfig(r.local, r.host, r.tag, r.exclude)
	if err != nil {
		return nil, err
	}
	order, hosts, err := parallelHosts(resolved, target, opts)
	if err != nil {
		return nil, err
	}
	whole := []parallel.TaskInfo{{Name: r.name, AllowedHosts: r.task.Hosts}}
	if err := applySubtaskHosts(whole, target, order); err != nil {
		return nil, err
	}
	order, _ = taskHostsOnly(resolved.Project, r.name, order, hosts)
	return order, nil
}

// printWholeDryRun shows the plan of a run that isn't split. hosts and excluded
// are for --exclude-host, and empty without it. exclusive is whether the run
// takes its host for itself.
func printWholeDryRun(name, where string, task *config.TaskConfig, args, hosts, excluded []string, exclusive bool) error {
	cmd, err := effectiveTaskCommand(task, args)
	if err != nil {
		return err
	}
	fmt.Printf("Dry run for task: %s\n\n%s\n", name, where)
	if task.Setup != "" {
		fmt.Printf("  $ %s\n", task.Setup)
	}
	fmt.Printf("  $ %s\n\n", cmd)
	if exclusive {
		fmt.Print("Exclusive: takes the whole host\n\n")
	}
	if len(hosts) > 0 {
		fmt.Printf("Available hosts: %s\n", strings.Join(hosts, ", "))
	}
	if len(excluded) > 0 {
		printExcludedHosts(excluded)
		fmt.Println()
	}
	fmt.Println("No changes made (dry run).")
	return nil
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
	if err := printWholeDryRun(opts.TaskName, "Runs whole on this machine:", task, opts.Args, nil, opts.Exclude, exclusiveOr(opts.Exclusive, task.Exclusive)); err != nil {
		return 1, err
	}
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
		Exclude:      opts.Exclude,
		ProbeTimeout: opts.ProbeTimeout,
		Quiet:        Quiet(),
		Local:        opts.Local,
		Exclusive:    opts.Exclusive,
	})
}

// noHostReached reports whether the run failed because no host could be
// connected to, so nothing ran anywhere. A host that answered but was busy,
// missing a tool or couldn't be synced counts as reached: the suite must not
// run a second time for those.
func noHostReached(result *parallel.Result) bool {
	return len(result.TaskResults) > 0 && !result.HostReached
}

// checkTaskTools returns a parallel.Config.CheckTask that fails when the host
// misses a tool the project, the host or the task requires, as a plain run of
// the task would.
func checkTaskTools(resolved *config.ResolvedConfig) func(context.Context, *host.Connection, parallel.TaskInfo) error {
	return func(ctx context.Context, conn *host.Connection, task parallel.TaskInfo) error {
		reqs := require.Merge(resolved.Project.Require, conn.Host.Require, task.Require)
		if len(reqs) == 0 {
			return nil
		}
		results, err := require.CheckAll(ctx, conn, reqs, require.GlobalCache())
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
	if task.Setup != "" {
		fmt.Fprintf(&b, "Setup (once per host): %s\n", task.Setup)
	}
	fmt.Fprintf(&b, "\nWith no arguments, the whole suite runs as %d shards over the available hosts:\n", task.Shards)
	fmt.Fprintf(&b, "  rr %s  =>  %s, ...\n", name, plainRun(config.ShardRun(task.Run, 1, task.Shards)))
	if task.ShardWithArgs {
		fmt.Fprintf(&b, "\nWith arguments it still runs as %d shards. Each shard gets the arguments.\n", task.Shards)
	} else {
		fmt.Fprintf(&b, "\nWith arguments it runs once, on one host. Use this for the tests you're working on:\n")
		fmt.Fprintf(&b, "  rr %s <path or filter>\n", name)
	}
	fmt.Fprintf(&b, "\n--shards N sets the shard count with or without arguments. --shards 1 runs everything on one host.\n")
	return b.String()
}

// plainRun is a run command as it reads with no args.
func plainRun(run string) string {
	cmd, _ := config.ExpandArgs(run, nil)
	return cmd
}
