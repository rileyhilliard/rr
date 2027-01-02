package cli

import (
	"fmt"
	"os"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/ui"
	"github.com/spf13/cobra"
)

// Command-specific flags
var (
	runHostFlag              string
	runTagFlag               string
	runExcludeFlags          []string
	runProbeTimeoutFlag      string
	runLocalFlag             bool
	runSkipRequirementsFlag  bool
	runRepeatFlag            int
	runPullFlags             []string
	runPullDestFlag          string
	runCwdFlag               string
	execHostFlag             string
	execTagFlag              string
	execExcludeFlags         []string
	execProbeTimeoutFlag     string
	execLocalFlag            bool
	execSkipRequirementsFlag bool
	execPullFlags            []string
	execPullDestFlag         string
	execCwdFlag              string
	runTailFlag              int
	execTailFlag             int
	runTTYFlag               bool
	execTTYFlag              bool
	runExclusiveFlag         *bool
	execExclusiveFlag        *bool
	syncHostFlag             string
	syncTagFlag              string
	syncProbeTimeoutFlag     string
	syncDryRun               bool
	pruneHostFlag            string
	pruneDryRun              bool
	pullHostFlag             string
	pullTagFlag              string
	pullProbeTimeoutFlag     string
	pullDestFlag             string
	pullDryRun               bool
	initHostFlag             string
	initRemoteDirFlag        string
	initNameFlag             string
	initForce                bool
	initNonInteractive       bool
	initSkipProbe            bool
	monitorHostsFlag         string
	monitorIntervalFlag      string
	monitorForFlag           string
	monitorOnceFlag          bool
	monitorJSONFlag          bool
	hostAddSkipProbe         bool
	unlockAllFlag            bool
	unlockSlotFlag           int
	provisionHostFlag        string
	provisionCheckOnly       bool
	provisionAutoYes         bool
)

// runCmd syncs code and executes a command on the remote host
var runCmd = &cobra.Command{
	Use:   "run [command]",
	Short: "Sync code and run command on remote host",
	Long: `Sync local code to the remote host and execute the specified command.

This is the primary command for running builds, tests, or any command remotely.
Files are synced using rsync, then the command runs in the remote project directory.

Examples:
  rr run "make test"
  rr run "npm run build"
  rr run --host mini "cargo test"`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if runRepeatFlag < 0 {
			return errors.New(errors.ErrConfig,
				fmt.Sprintf("--repeat must be >= 0, got %d", runRepeatFlag),
				"Use --repeat with a positive number like --repeat 5")
		}
		return runCommand(args, runCmdFlags{
			Verb:             "run",
			Host:             runHostFlag,
			Tag:              runTagFlag,
			Exclude:          runExcludeFlags,
			ProbeTimeout:     runProbeTimeoutFlag,
			Local:            runLocalFlag,
			SkipRequirements: runSkipRequirementsFlag,
			Repeat:           runRepeatFlag,
			Pull:             runPullFlags,
			PullDest:         runPullDestFlag,
			RemoteCWD:        runCwdFlag,
			Tail:             runTailFlag,
			TTY:              runTTYFlag,
			Exclusive:        runExclusiveFlag,
		})
	},
}

// execCmd executes a command on the remote host without syncing
var execCmd = &cobra.Command{
	Use:   "exec [command]",
	Short: "Run command on remote host without syncing",
	Long: `Execute a command on the remote host without syncing files first.

Useful for quick commands, checking status, or when files are already synced.

Examples:
  rr exec "ls -la"
  rr exec "git status"
  rr exec "cat /var/log/app.log"`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runCommand(args, runCmdFlags{
			Verb:             "exec",
			Host:             execHostFlag,
			Tag:              execTagFlag,
			Exclude:          execExcludeFlags,
			ProbeTimeout:     execProbeTimeoutFlag,
			Local:            execLocalFlag,
			SkipRequirements: execSkipRequirementsFlag,
			SkipSync:         true, // Key difference from run
			Pull:             execPullFlags,
			PullDest:         execPullDestFlag,
			RemoteCWD:        execCwdFlag,
			Tail:             execTailFlag,
			TTY:              execTTYFlag,
			Exclusive:        execExclusiveFlag,
		})
	},
}

// syncCmd syncs code to the remote host without executing
var syncCmd = &cobra.Command{
	Use:   "sync",
	Short: "Sync code to remote host",
	Long: `Sync local code to the remote host without running any command.

Uses rsync for efficient incremental file transfer.

Examples:
  rr sync
  rr sync --dry-run
  rr sync --host mini`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return syncCommand(syncHostFlag, syncTagFlag, syncProbeTimeoutFlag, syncDryRun)
	},
}

// pullCmd downloads files from the remote host
var pullCmd = &cobra.Command{
	Use:   "pull <pattern> [pattern...]",
	Short: "Pull files from remote host",
	Long: `Download files from the remote host to the local machine.

Uses rsync for efficient file transfer. Supports glob patterns
which are expanded on the remote side.

Examples:
  rr pull coverage.xml
  rr pull "dist/*.whl" --dest ./artifacts/
  rr pull coverage.xml htmlcov/
  rr pull --host mini "logs/*.log"`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return pullCommand(args, pullDestFlag, pullHostFlag, pullTagFlag, pullProbeTimeoutFlag, pullDryRun)
	},
}

// initCmd creates a new .rr.yaml configuration
var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Create .rr.yaml configuration",
	Long: `Initialize a new Road Runner configuration file.

Creates a .rr.yaml file in the current directory with sensible defaults.
Guides you through SSH host configuration with interactive prompts.

In non-interactive mode (--non-interactive or CI=true), requires --host flag.

Environment Variables:
  RR_HOST             SSH host (user@hostname or SSH config alias)
  RR_HOST_NAME        Friendly name for the host
  RR_REMOTE_DIR       Remote directory path
  RR_NON_INTERACTIVE  Set to "true" for non-interactive mode

Examples:
  rr init
  rr init --host myserver
  rr init --force
  rr init --non-interactive --host user@server --remote-dir ~/projects
  CI=true rr init --host myserver --skip-probe`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return initCommand(InitOptions{
			Host:           initHostFlag,
			Name:           initNameFlag,
			Dir:            initRemoteDirFlag,
			Overwrite:      initForce,
			NonInteractive: initNonInteractive,
			SkipProbe:      initSkipProbe,
		})
	},
}

// setupCmd sets up rr for a project, or SSH for one host
var setupCmd = &cobra.Command{
	Use:   "setup [host]",
	Short: "Set up rr for this project, or SSH keys for a host",
	Long: `With no host, set up rr for the project in the current directory.

Detects the project's stack (go.mod, package.json, pyproject.toml,
Cargo.toml, Makefile) and writes a .rr.yaml with matching require: and
tasks: entries when the project has none. An existing .rr.yaml is left
alone. Then reports the configured hosts, the remaining setup steps in
order, and a guide for each step and its failures. Run it again to see
what's left.

With a host (a configured one, or an SSH target), set up SSH authentication
for it:
  - SSH key generation (if needed)
  - Key deployment to the remote host
  - Connection testing

Examples:
  rr setup
  rr setup myserver
  rr setup user@192.168.1.100`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return ProjectSetup()
		}
		return setupCommand(args[0])
	},
}

// statusCmd shows connection and sync status
var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show connection and sync status",
	Long: `Check the connection to each of the project's hosts.

Shows:
  - Each SSH alias, whether it connects and how fast
  - The host a run tries first
  - The remote directory this project syncs to

For who holds each host's lock, use 'rr ps'.

Examples:
  rr status
  rr status --json`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return errors.NewNotImplemented("status")
	},
}

// monitorCmd shows a dashboard, a snapshot or a stream of readings.
var monitorCmd = &cobra.Command{
	Use:   "monitor",
	Short: "Watch host metrics or print a snapshot",
	Long: `Monitor the project's hosts, or every configured host outside a project.

For scripts and agents, use --json to record CPU, RAM and who holds each host
while something runs. Use it instead of a loop around --once so each host
needs only one login. A finished run already includes CPU and RAM in its result.

The watch writes one JSON reading per interval and an end line. A late host's
sample goes in the next reading. Use --once for a single snapshot in text
or --once --json for a single JSON document.

With no flags, rr monitor opens the interactive dashboard.

Keyboard shortcuts:
  q / Ctrl+C  Quit
  r           Force refresh
  s           Cycle sort order (name/CPU/RAM/GPU)
  up/k        Select previous host
  down/j      Select next host
  Enter       Expand selected host details
  Esc         Collapse / go back
  p           Cycle process sort (CPU/MEM, detail view)
  ?           Show help

Examples:
  rr monitor --json --interval 5s --for 10m
  rr monitor --json --hosts mini,workstation
  rr monitor --once --json
  rr monitor --once --json --hosts gpu-box
  rr monitor --once
  rr monitor
  rr monitor --interval 5s`,
	PreRun: func(cmd *cobra.Command, args []string) {
		// The TUI always wants colors even though the default output mode is
		// machine-readable. --json must stay clean, so leave colors off there.
		if !noColor && !monitorJSONFlag {
			ui.EnableColors()
		}
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		intervalSet := cmd.Flags().Changed("interval")
		if err := validateMonitorFlags(intervalSet, cmd.Flags().Changed("for")); err != nil {
			return err
		}

		if monitorOnceFlag {
			return monitorOnceCommand(monitorHostsFlag, monitorJSONFlag)
		}
		if monitorJSONFlag {
			return monitorWatchCommand(cmd.Context(), monitorHostsFlag, intervalSet)
		}

		// Parse the interval only when the flag was explicitly set; otherwise
		// monitorCommand resolves it from project config (falling back to 1s).
		var interval time.Duration
		if intervalSet {
			parsed, err := time.ParseDuration(monitorIntervalFlag)
			if err != nil {
				return errors.WrapWithCode(err, errors.ErrConfig,
					fmt.Sprintf("'%s' doesn't look like a valid interval", monitorIntervalFlag),
					"Try something like 2s, 5s, or 1m.")
			}
			if parsed < 500*time.Millisecond {
				return errors.New(errors.ErrConfig,
					"That interval is too short",
					"Keep it at 500ms or above to avoid hammering the hosts.")
			}
			interval = parsed
		}

		return monitorCommand(monitorHostsFlag, interval, intervalSet)
	},
}

// doctorCmd diagnoses connection and configuration issues
var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Diagnose connection and config issues",
	Long: `Run diagnostic checks to identify and fix common issues.

Checks:
  - Configuration validity (project and global config, reserved task names)
  - SSH keys, agent, and key permissions
  - SSH connectivity to the project's hosts (every global host outside a
    project), and which remote directory this tree syncs to
  - Local rsync
  - With --requirements: the project's required tools and rsync on each host
  - With --path: PATH differences between login and interactive shells

Checks are graded by whether a run would fail. Exits 1 if any check fails
and 0 when there are only warnings. An unreachable host is a warning while
another host is reachable or local_fallback would take over.

Examples:
  rr doctor
  rr doctor --requirements
  rr doctor --fix`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return errors.NewNotImplemented("doctor")
	},
}

// completionCmd generates shell completion scripts
var completionCmd = &cobra.Command{
	Use:   "completion [bash|zsh|fish|powershell]",
	Short: "Generate shell completion script",
	Long: `Generate shell completion scripts for rr.

Examples:
  # Bash
  rr completion bash > /etc/bash_completion.d/rr

  # Zsh
  rr completion zsh > "${fpath[1]}/_rr"

  # Fish
  rr completion fish > ~/.config/fish/completions/rr.fish`,
	ValidArgs: []string{"bash", "zsh", "fish", "powershell"},
	Args:      cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
	RunE: func(cmd *cobra.Command, args []string) error {
		switch args[0] {
		case "bash":
			return rootCmd.GenBashCompletion(os.Stdout)
		case "zsh":
			return rootCmd.GenZshCompletion(os.Stdout)
		case "fish":
			return rootCmd.GenFishCompletion(os.Stdout, true)
		case "powershell":
			return rootCmd.GenPowerShellCompletion(os.Stdout)
		default:
			return errors.New(errors.ErrExec,
				fmt.Sprintf("Don't know that shell: %s", args[0]),
				"Supported: bash, zsh, fish, powershell")
		}
	},
}

// hostCmd is the parent command for host management
var hostCmd = &cobra.Command{
	Use:   "host",
	Short: "Manage configured hosts",
	Long: `Add, remove, and list remote hosts in your configuration.

Similar to 'git remote', this command manages the hosts that rr can connect to.
Each host can have multiple SSH connection fallbacks (e.g., LAN, Tailscale, VPN).

Examples:
  rr host list              # List all configured hosts
  rr host add               # Add a new host interactively
  rr host remove myserver   # Remove a host`,
}

// hostAddCmd adds a new host
var hostAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Add a new host",
	Long: `Add a new host to your configuration.

Launches an interactive wizard to configure the host's SSH connections,
friendly name, and remote directory. The wizard also offers this machine
as a local host, which runs in place in the project directory with no SSH
or sync. Only one host can be local.

Pass --name with --ssh (or --local) to skip the wizard.

A host takes one run at a time. --slots lets several use it at once.

Examples:
  rr host add
  rr host add --skip-probe
  rr host add --name gpu-box --ssh gpu.local --tag gpu
  rr host add --name runner --ssh runner.local --slots 4
  rr host add --local --name dev --tag fast`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return hostAdd(HostAddOptions{
			SkipProbe: hostAddSkipProbe,
		})
	},
}

// hostRemoveCmd removes a host
var hostRemoveCmd = &cobra.Command{
	Use:     "remove [name]",
	Aliases: []string{"rm"},
	Short:   "Remove a host",
	Long: `Remove a host from your configuration.

If no name is provided, shows a picker to select the host to remove.
If the host is reachable, this also deletes its remote directory, with
${PROJECT} expanded for the directory you're in. It asks before removing.

Examples:
  rr host remove           # Interactive selection
  rr host remove myserver
  rr host rm old-machine`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := ""
		if len(args) > 0 {
			name = args[0]
		}
		return hostRemove(name)
	},
}

// hostListCmd lists all hosts
var hostListCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List configured hosts",
	Long: `List all hosts configured in ~/.rr/config.yaml.

Shows each host's name, SSH connections and directory, and its slots when it
has more than one.

Examples:
  rr host list
  rr host ls`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return hostList()
	},
}

// unlockCmd releases the lock on a remote host
var unlockCmd = &cobra.Command{
	Use:   "unlock [host]",
	Short: "Release lock on remote host",
	Long: `Force-release the lock on a remote host.

Use this when a lock is stuck due to a crashed process or lost connection.
The lock is per host, not per project: it's the rr.lock directory under the
project's lock.dir (default /tmp/rr-locks), so releasing it frees the host for
every project that shares that lock.dir.

If no host is specified and only one host is configured, that host is
unlocked; otherwise --pretty shows a picker and structured mode asks you to
name one. With --all, releases locks on the project's hosts, or on every
configured host when run outside a project.

On a host with slots this releases every run there, live ones too. --slot
releases only the run that has that slot, and 'rr ps' shows who has which. No
command is stopped.

Examples:
  rr unlock              # Unlock the only host, or pick one
  rr unlock dev-box      # Unlock specific host
  rr unlock dev-box --slot 1  # Release only the run in slot 1
  rr unlock --all        # Unlock the project's hosts`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		hostArg := ""
		if len(args) > 0 {
			hostArg = args[0]
		}
		opts := UnlockOptions{Host: hostArg, All: unlockAllFlag}
		if cmd.Flags().Changed("slot") {
			opts.Slot = &unlockSlotFlag
		}
		return unlockCommand(opts)
	},
}

// pruneCmd removes synced directories nothing needs any more from the hosts
var pruneCmd = &cobra.Command{
	Use:   "prune",
	Args:  cobra.NoArgs,
	Short: "Remove synced directories nothing needs from the hosts",
	Long: `Remove synced directories nothing needs any more from the project's hosts.

rr looks at the directories beside the project's own on each host and removes:

  worktree_gone  "<repo>@<worktree>" directories of this project whose git
                 worktree no longer exists, in this clone or another one
  source_gone    directories synced from this machine more than an hour ago
                 whose local directory no longer exists. One that other
                 checkouts or machines sync to as well also has to be idle
  idle           directories synced from this machine and not used again for
                 14 days (defaults.prune_idle_days in ~/.rr/config.yaml, 0 to
                 keep them)

The last two cover every project on this machine that syncs to the same parent
directory, except projects with sync.prune_worktrees: false. Directories synced
from other machines stay, as do copies made on the host and the current
project's own.

A host that is running something is left alone and reported as busy, and the
command exits 1. Run it again later. --dry-run works on busy hosts too.

Every sync does this by itself for the host it uses, unless the project sets
sync.prune_worktrees: false. Run this for hosts no sync has reached lately, for
directories an older rr synced, or to preview with --dry-run. The space is
freed in the background on the host, so it can take a while to show up.

Examples:
  rr prune                 # every project host
  rr prune --dry-run       # list what would be removed
  rr prune --host m4-mini  # one host`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return pruneCommand(PruneOptions{Host: pruneHostFlag, DryRun: pruneDryRun})
	},
}

// tasksCmd lists available tasks
var tasksCmd = &cobra.Command{
	Use:   "tasks",
	Short: "List available tasks",
	Long: `List all tasks defined in your .rr.yaml configuration.

Shows task names, descriptions, commands, and any host restrictions.
Tasks can be run directly as top-level commands (e.g., 'rr test').

Examples:
  rr tasks`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return ListTasks()
	},
}

// provisionCmd installs required tools on remote hosts
var provisionCmd = &cobra.Command{
	Use:   "provision",
	Short: "Install required tools on remote hosts",
	Long: `Check and install required tools on remote hosts.

Reads the 'require' field from project and host configs, checks which
tools are missing, and offers to install tools that have built-in
installers (40+ common dev tools supported). Without a terminal to ask on,
it installs them without asking.

Examples:
  rr provision              # Check and install on all hosts
  rr provision --host mini  # Provision specific host
  rr provision --check      # Report status without installing
  rr provision --yes        # Auto-confirm installations`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return provisionCommand(ProvisionOptions{
			Host:       provisionHostFlag,
			CheckOnly:  provisionCheckOnly,
			AutoYes:    provisionAutoYes,
			MachineOut: MachineMode(),
		})
	},
}

func init() {
	// run command flags
	runCmd.Flags().StringVar(&runHostFlag, "host", "", "target host name")
	runCmd.Flags().StringVar(&runTagFlag, "tag", "", "select host by tag")
	addExcludeHostFlag(runCmd, &runExcludeFlags)
	runCmd.Flags().StringVar(&runProbeTimeoutFlag, "probe-timeout", "", "SSH probe timeout (e.g., 5s, 2m)")
	runCmd.Flags().BoolVar(&runLocalFlag, "local", false, "force local execution (skip remote hosts)")
	runCmd.Flags().BoolVar(&runSkipRequirementsFlag, "skip-requirements", false, "skip requirement checks")
	runCmd.Flags().IntVar(&runRepeatFlag, "repeat", 0, "run command N times in parallel across available hosts (for flake detection)")
	runCmd.Flags().StringArrayVar(&runPullFlags, "pull", nil, "pull files from remote after command (can be repeated)")
	runCmd.Flags().StringVar(&runPullDestFlag, "pull-dest", "", "destination directory for pulled files (default: current directory)")
	runCmd.Flags().StringVar(&runCwdFlag, "cwd", "", "subdirectory to cd into on remote before running (relative to project root)")
	runCmd.Flags().IntVar(&runTailFlag, "tail", 0, "print the last N lines of the run log after completion")
	runCmd.Flags().BoolVar(&runTTYFlag, "tty", false, ttyFlagUsage)
	addExclusiveFlag(runCmd, &runExclusiveFlag)

	// exec command flags
	execCmd.Flags().StringVar(&execHostFlag, "host", "", "target host name")
	execCmd.Flags().StringVar(&execTagFlag, "tag", "", "select host by tag")
	addExcludeHostFlag(execCmd, &execExcludeFlags)
	execCmd.Flags().StringVar(&execProbeTimeoutFlag, "probe-timeout", "", "SSH probe timeout (e.g., 5s, 2m)")
	execCmd.Flags().BoolVar(&execSkipRequirementsFlag, "skip-requirements", false, "skip requirement checks")
	execCmd.Flags().BoolVar(&execLocalFlag, "local", false, "force local execution (skip remote hosts)")
	execCmd.Flags().StringArrayVar(&execPullFlags, "pull", nil, "pull files from remote after command (can be repeated)")
	execCmd.Flags().StringVar(&execPullDestFlag, "pull-dest", "", "destination directory for pulled files (default: current directory)")
	execCmd.Flags().StringVar(&execCwdFlag, "cwd", "", "subdirectory to cd into on remote before running (relative to project root)")
	execCmd.Flags().IntVar(&execTailFlag, "tail", 0, "print the last N lines of the run log after completion")
	execCmd.Flags().BoolVar(&execTTYFlag, "tty", false, ttyFlagUsage)
	addExclusiveFlag(execCmd, &execExclusiveFlag)

	// sync command flags
	syncCmd.Flags().StringVar(&syncHostFlag, "host", "", "target host name")
	syncCmd.Flags().StringVar(&syncTagFlag, "tag", "", "select host by tag")
	syncCmd.Flags().StringVar(&syncProbeTimeoutFlag, "probe-timeout", "", "SSH probe timeout (e.g., 5s, 2m)")
	syncCmd.Flags().BoolVar(&syncDryRun, "dry-run", false, "show what would be synced without syncing")

	// pull command flags
	pullCmd.Flags().StringVar(&pullHostFlag, "host", "", "target host name")
	pullCmd.Flags().StringVar(&pullTagFlag, "tag", "", "select host by tag")
	pullCmd.Flags().StringVar(&pullProbeTimeoutFlag, "probe-timeout", "", "SSH probe timeout (e.g., 5s, 2m)")
	pullCmd.Flags().StringVar(&pullDestFlag, "dest", "", "local destination directory (default: current directory)")
	pullCmd.Flags().BoolVar(&pullDryRun, "dry-run", false, "show what would be pulled without pulling")

	// init command flags
	initCmd.Flags().StringVar(&initHostFlag, "host", "", "SSH host (user@hostname or SSH config alias)")
	initCmd.Flags().StringVar(&initRemoteDirFlag, "remote-dir", "", "remote directory path (default: ~/rr/${PROJECT})")
	initCmd.Flags().StringVar(&initNameFlag, "name", "", "friendly name for the host (default: extracted from host)")
	initCmd.Flags().BoolVarP(&initForce, "force", "f", false, "overwrite existing config without prompting")
	initCmd.Flags().BoolVar(&initNonInteractive, "non-interactive", false, "skip interactive prompts, use flags and defaults")
	initCmd.Flags().BoolVar(&initSkipProbe, "skip-probe", false, "skip SSH connection testing")

	// monitor command flags
	monitorCmd.Flags().StringVar(&monitorHostsFlag, "hosts", "", "filter to specific hosts (comma-separated)")
	monitorCmd.Flags().StringVar(&monitorIntervalFlag, "interval", "", "refresh interval (watch 5s, minimum 2s, dashboard monitor.interval or 1s)")
	monitorCmd.Flags().StringVar(&monitorForFlag, "for", "30m", "how long to watch with --json")
	monitorCmd.Flags().BoolVar(&monitorOnceFlag, "once", false, "print a single fleet snapshot and exit (no TUI)")
	monitorCmd.Flags().BoolVar(&monitorJSONFlag, "json", false, "stream JSON readings or print one JSON snapshot with --once")

	// host command flags
	hostAddCmd.Flags().BoolVar(&hostAddSkipProbe, "skip-probe", false, "skip SSH connection testing")
	hostAddCmd.Flags().StringVar(&hostAddName, "name", "", "friendly name for the host (for non-interactive mode)")
	hostAddCmd.Flags().StringVar(&hostAddSSH, "ssh", "", "SSH hostname/alias, comma-separated for multiple (for non-interactive mode)")
	hostAddCmd.Flags().StringVar(&hostAddDir, "dir", "", "remote directory path (default: ~/rr/${PROJECT})")
	hostAddCmd.Flags().BoolVar(&hostAddLocal, "local", false, "this machine: run in place in the project directory, no SSH or sync (needs --name)")
	hostAddCmd.Flags().StringSliceVar(&hostAddTags, "tag", nil, "host tags (can be repeated)")
	hostAddCmd.Flags().StringSliceVar(&hostAddEnv, "env", nil, "environment variables as KEY=VALUE (can be repeated)")
	hostAddCmd.Flags().Func("slots", fmt.Sprintf("let `N` runs use the host at once, 1 to %d (default 1)", config.MaxSlots), setHostAddSlots)

	// host list flags
	hostListCmd.Flags().BoolVar(&hostListJSON, "json", false, "output in JSON format")

	// unlock command flags
	unlockCmd.Flags().BoolVarP(&unlockAllFlag, "all", "a", false, "unlock the project's hosts, or every configured host outside a project")
	unlockCmd.Flags().IntVar(&unlockSlotFlag, "slot", 0, "release only the run with this slot, on a host that several share")

	// tasks command flags
	tasksCmd.Flags().BoolVar(&tasksJSON, "json", false, "output in JSON format")

	// prune command flags
	pruneCmd.Flags().StringVar(&pruneHostFlag, "host", "", "target a single host (default: all project hosts)")
	pruneCmd.Flags().BoolVar(&pruneDryRun, "dry-run", false, "list what would be removed, with the reason, and remove nothing")

	// provision command flags
	provisionCmd.Flags().StringVar(&provisionHostFlag, "host", "", "target specific host (default: all project hosts)")
	provisionCmd.Flags().BoolVar(&provisionCheckOnly, "check", false, "report status without installing (dry-run)")
	provisionCmd.Flags().BoolVarP(&provisionAutoYes, "yes", "y", false, "auto-confirm installations (skip prompts)")

	// Register host subcommands
	hostCmd.AddCommand(hostAddCmd)
	hostCmd.AddCommand(hostRemoveCmd)
	hostCmd.AddCommand(hostListCmd)

	// Register all commands
	rootCmd.AddCommand(runCmd)
	rootCmd.AddCommand(execCmd)
	rootCmd.AddCommand(syncCmd)
	rootCmd.AddCommand(pullCmd)
	rootCmd.AddCommand(initCmd)
	rootCmd.AddCommand(setupCmd)
	rootCmd.AddCommand(statusCmd)
	rootCmd.AddCommand(monitorCmd)
	rootCmd.AddCommand(doctorCmd)
	rootCmd.AddCommand(completionCmd)
	rootCmd.AddCommand(hostCmd)
	rootCmd.AddCommand(unlockCmd)
	rootCmd.AddCommand(tasksCmd)
	rootCmd.AddCommand(pruneCmd)
	rootCmd.AddCommand(provisionCmd)
}
