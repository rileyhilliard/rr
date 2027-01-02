package config

import (
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// CurrentConfigVersion is the schema version for the config file.
// Increment when making breaking changes to the config structure.
const CurrentConfigVersion = 1

// CurrentGlobalConfigVersion is the schema version for the global config file.
const CurrentGlobalConfigVersion = 1

// GlobalConfig represents the global ~/.rr/config.yaml configuration file.
// This contains personal host configurations that shouldn't be shared with a team.
type GlobalConfig struct {
	Version  int             `yaml:"version" mapstructure:"version"`
	Hosts    map[string]Host `yaml:"hosts" mapstructure:"hosts"`
	Defaults GlobalDefaults  `yaml:"defaults" mapstructure:"defaults"`
	Logs     LogsConfig      `yaml:"logs" mapstructure:"logs"`

	// Warnings are non-fatal problems found while loading (unknown keys).
	// Populated by LoadGlobal; never read from or written to YAML.
	Warnings []Warning `yaml:"-" mapstructure:"-"`
}

// LocalFallbackMode controls when rr falls back to local execution.
type LocalFallbackMode string

const (
	// LocalFallbackNever disables local fallback entirely.
	LocalFallbackNever LocalFallbackMode = "never"
	// LocalFallbackOnUnreachable falls back only when hosts are down or
	// unconfigured; hosts that are merely busy (locked) cause a wait/error.
	LocalFallbackOnUnreachable LocalFallbackMode = "on-unreachable"
	// LocalFallbackAlways falls back when hosts are unreachable OR all locked.
	LocalFallbackAlways LocalFallbackMode = "always"
)

// Enabled reports whether any form of local fallback is allowed.
func (m LocalFallbackMode) Enabled() bool {
	return m == LocalFallbackOnUnreachable || m == LocalFallbackAlways
}

// Valid reports whether the mode is one of the recognized values.
func (m LocalFallbackMode) Valid() bool {
	switch m {
	case LocalFallbackNever, LocalFallbackOnUnreachable, LocalFallbackAlways:
		return true
	}
	return false
}

// GlobalDefaults contains default settings for host selection and connection.
type GlobalDefaults struct {
	// ProbeTimeout is how long to wait when probing SSH hosts.
	ProbeTimeout time.Duration `yaml:"probe_timeout" mapstructure:"probe_timeout"`

	// LocalFallback controls falling back to local execution: never,
	// on-unreachable, or always. Booleans are accepted for backwards
	// compatibility (true = always, false = never).
	LocalFallback LocalFallbackMode `yaml:"local_fallback" mapstructure:"local_fallback"`

	// RewritePaths controls rewriting local absolute paths in commands and
	// task args to their remote equivalents before execution. Unset means
	// enabled; set to false to pass paths through untouched.
	RewritePaths *bool `yaml:"rewrite_paths,omitempty" mapstructure:"rewrite_paths"`

	// PruneIdleDays is how many days a synced directory may go without a sync
	// before a later sync from this machine to the same host removes it. Unset
	// means DefaultPruneIdleDays; 0 keeps them forever.
	PruneIdleDays *int `yaml:"prune_idle_days,omitempty" mapstructure:"prune_idle_days"`
}

// DefaultPruneIdleDays is GlobalDefaults.PruneIdleDays when it isn't set.
const DefaultPruneIdleDays = 14

// ProjectDefaults contains default settings applied to all tasks in a project.
// These are merged with host-level and task-level settings.
type ProjectDefaults struct {
	// Setup commands run before each task command.
	// These are prepended after host setup_commands but before the task command.
	// Useful for sourcing environments, setting shell options, etc.
	Setup []string `yaml:"setup" mapstructure:"setup"`

	// Env contains environment variables applied to all tasks.
	// These override host env but are overridden by task-specific env.
	Env map[string]string `yaml:"env" mapstructure:"env"`

	// Hosts is the hosts: list for every task that has none of its own.
	// Loading copies it into those tasks (see applyDefaultHosts), so the rest
	// of rr only reads TaskConfig.Hosts.
	Hosts []string `yaml:"hosts,omitempty" mapstructure:"hosts"`
}

// Config represents the project-level .rr.yaml configuration file.
// This is shareable with the team and doesn't contain host connection details.
type Config struct {
	Version       int                `yaml:"version" mapstructure:"version"`
	Host          string             `yaml:"host,omitempty" mapstructure:"host"`   // Single host reference (backwards compat)
	Hosts         []string           `yaml:"hosts,omitempty" mapstructure:"hosts"` // Multiple host references for load balancing
	LocalFallback *LocalFallbackMode `yaml:"local_fallback,omitempty" mapstructure:"local_fallback"`
	RewritePaths  *bool              `yaml:"rewrite_paths,omitempty" mapstructure:"rewrite_paths"` // overrides defaults.rewrite_paths

	Defaults ProjectDefaults       `yaml:"defaults" mapstructure:"defaults"`
	Sync     SyncConfig            `yaml:"sync" mapstructure:"sync"`
	Lock     LockConfig            `yaml:"lock" mapstructure:"lock"`
	Tasks    map[string]TaskConfig `yaml:"tasks" mapstructure:"tasks"`
	Monitor  MonitorConfig         `yaml:"monitor" mapstructure:"monitor"`

	// Require lists tools that must be available on remote hosts.
	// Checked before sync; uses built-in installers when available.
	Require []string `yaml:"require,omitempty" mapstructure:"require"`

	// Warnings are non-fatal problems found while loading: unknown keys,
	// the removed output: section, and task settings that have no effect
	// where they're placed. Populated by Load; never read from or written
	// to YAML. Load doesn't print them; the CLI emits them once per run.
	Warnings []Warning `yaml:"-" mapstructure:"-"`
}

// Warning is a non-fatal config problem recorded during Load or LoadGlobal.
type Warning struct {
	// File is the config file the warning came from.
	File string
	// Key is the dotted path of the offending key, e.g. "tasks.test.pull".
	Key string
	// Message says what's wrong.
	Message string
	// Suggestion says how to fix it.
	Suggestion string
}

// Host defines a remote machine and its connection settings.
type Host struct {
	// Local makes this host the machine rr runs on. A local host is in
	// rotation like any other (host order, lock, --host, --tag, parallel
	// workers) but runs commands in the local project directory: nothing is
	// synced or pulled, and SSH and Dir must be unset.
	Local bool `yaml:"local,omitempty" mapstructure:"local"`

	// SSH connection strings. All aliases are dialed in parallel and the
	// earliest-listed alias that connects wins, so list the preferred
	// route (e.g. LAN) first. Each is [user@]host[:port], where host is a
	// hostname, an SSH config alias, or an IP address (IPv6 with a port
	// needs brackets: [fd00::1]:2222). A user or port here wins over
	// ~/.ssh/config.
	SSH []string `yaml:"ssh,omitempty" mapstructure:"ssh"`

	// Dir is the working directory on remote (where files sync to).
	// Supports variable expansion: ${PROJECT}, ${USER}, ${HOME}, and ~.
	Dir string `yaml:"dir,omitempty" mapstructure:"dir"`

	// Tags for filtering hosts with --tag flag.
	Tags []string `yaml:"tags,omitempty" mapstructure:"tags"`

	// Env contains environment variables specific to this host.
	Env map[string]string `yaml:"env,omitempty" mapstructure:"env"`

	// Shell specifies how to invoke the shell for commands.
	// Default is "${SHELL:-/bin/bash} -c". On a remote host commands are
	// prefixed with sourcing ~/.bashrc and ~/.zshrc (when present) so PATH
	// setup from tools like nvm or pyenv is available, whatever shell is
	// used. A local host skips that and keeps rr's own environment.
	// Format: "<shell> <flags> <command-flag>" where the command will be appended.
	Shell string `yaml:"shell,omitempty" mapstructure:"shell"`

	// Slots is how many runs, or subtasks of parallel ones, may use this host at
	// once, up to MaxSlots. Nil means one (see SlotCount). A pointer, so that an explicit 0 is an
	// error instead of the default.
	Slots *int `yaml:"slots,omitempty" mapstructure:"slots"`

	// SetupCommands are run before each command (e.g., "source ~/.zshrc").
	// These are prepended to the actual command with && separators.
	SetupCommands []string `yaml:"setup_commands,omitempty" mapstructure:"setup_commands"`

	// Require lists tools that must be available on this host.
	// Uses built-in installers when available (go, node, cargo, etc.).
	Require []string `yaml:"require,omitempty" mapstructure:"require"`
}

// SlotCount is how many slots the host has.
func (h Host) SlotCount() int {
	if h.Slots == nil {
		return 1
	}
	return *h.Slots
}

// LockfileInvalidation maps a lockfile to remote directories that should be
// deleted when the lockfile has been modified since the last sync. This
// handles the case where a lockfile (e.g. bun.lock) changes locally but the
// corresponding install directory (e.g. node_modules/) is preserved on remote
// and never re-installed because the package manager sees no changes.
type LockfileInvalidation struct {
	// Lockfile is a filename relative to the project root (e.g. "bun.lock").
	Lockfile string `yaml:"lockfile" mapstructure:"lockfile"`

	// Dirs are remote directories to delete when the lockfile changes
	// (e.g. ["node_modules/", "frontend/node_modules/"]).
	Dirs []string `yaml:"dirs" mapstructure:"dirs"`
}

// SyncConfig controls file synchronization behavior.
type SyncConfig struct {
	// RespectGitignore adds --filter=':- .gitignore' to rsync so that
	// .gitignore patterns are applied as exclude rules during sync.
	RespectGitignore bool `yaml:"respect_gitignore" mapstructure:"respect_gitignore"`

	// Exclude patterns for files/dirs not sent to remote (rsync syntax).
	Exclude []string `yaml:"exclude" mapstructure:"exclude"`

	// Preserve patterns for files/dirs not deleted on remote even if missing locally.
	Preserve []string `yaml:"preserve" mapstructure:"preserve"`

	// Flags are extra rsync flags to pass.
	Flags []string `yaml:"flags" mapstructure:"flags"`

	// Invalidations maps lockfiles to remote directories to delete when the
	// lockfile changes. Prevents stale install directories (node_modules, .venv,
	// etc.) from being used after a lockfile update.
	Invalidations []LockfileInvalidation `yaml:"invalidations" mapstructure:"invalidations"`

	// WorktreeIsolation gives each linked git worktree its own remote
	// directory (${PROJECT} becomes "<repo>@<worktree>"). Defaults to true;
	// set false to share the main checkout's remote directory.
	WorktreeIsolation *bool `yaml:"worktree_isolation,omitempty" mapstructure:"worktree_isolation"`

	// PruneWorktrees lets a sync remove synced directories nothing needs any
	// more from the host it just used: "<repo>@<worktree>" directories whose
	// worktree is gone, and directories synced from this machine whose source
	// is gone or that sat idle (see GlobalDefaults.PruneIdleDays). Defaults to
	// true. With false, this project's syncs remove nothing, and its own
	// directories stay until `rr prune` is run and their worktree is gone.
	PruneWorktrees *bool `yaml:"prune_worktrees,omitempty" mapstructure:"prune_worktrees"`
}

// PruneWorktreesEnabled reports whether syncs may remove remote directories
// nothing needs any more (the default).
func (c SyncConfig) PruneWorktreesEnabled() bool {
	return c.PruneWorktrees == nil || *c.PruneWorktrees
}

// ReadSyncConfig reads the sync section of another project's config file, with
// the defaults filled in. Unlike Load it changes nothing in this process: Load
// applies the file's worktree_isolation, which decides what ${PROJECT} means
// for the run that's going on. A missing file is an fs.ErrNotExist error.
func ReadSyncConfig(path string) (SyncConfig, error) {
	raw, err := readConfigFile(path)
	if err != nil {
		return SyncConfig{}, fmt.Errorf("couldn't read %s: %w", path, err)
	}
	cfg, err := parseConfig(raw, path)
	if err != nil {
		return SyncConfig{}, err
	}
	return cfg.Sync, nil
}

// LockConfig controls the distributed lock behavior to prevent concurrent executions.
type LockConfig struct {
	// Enabled toggles locking on/off.
	Enabled bool `yaml:"enabled" mapstructure:"enabled"`

	// Timeout is how long to wait for a lock before giving up.
	Timeout time.Duration `yaml:"timeout" mapstructure:"timeout"`

	// WaitTimeout is how long to round-robin through hosts when all are
	// locked. What happens next depends on the local_fallback mode: with
	// never or on-unreachable, rr waits this long and then errors. With
	// always, rr falls back to local right away, unless a lock holder is on
	// this machine, in which case it waits this long before falling back.
	WaitTimeout time.Duration `yaml:"wait_timeout" mapstructure:"wait_timeout"`

	// Stale is when to consider a lock stale (holder probably crashed).
	Stale time.Duration `yaml:"stale" mapstructure:"stale"`

	// Dir is the directory where lock files are stored on the remote.
	Dir string `yaml:"dir" mapstructure:"dir"`
}

// TaskConfig defines a named task (command sequence).
type TaskConfig struct {
	// Description shown in rr --help.
	Description string `yaml:"description" mapstructure:"description"`

	// Run is the command to execute (for simple single-command tasks).
	Run string `yaml:"run" mapstructure:"run"`

	// Steps for multi-step tasks (mutually exclusive with Run).
	Steps []TaskStep `yaml:"steps" mapstructure:"steps"`

	// Depends lists tasks that must complete before this task runs.
	// Can be simple task names or parallel groups.
	// Simple: depends: [lint, test]
	// With parallel groups: depends: [{parallel: [lint, typecheck]}, test]
	Depends []DependencyItem `yaml:"depends" mapstructure:"depends"`

	// Hosts restricts this task to specific hosts.
	Hosts []string `yaml:"hosts" mapstructure:"hosts"`

	// Env contains environment variables for this task.
	Env map[string]string `yaml:"env" mapstructure:"env"`

	// Parallel is a list of task names to run concurrently.
	// When set, this task becomes a parallel orchestrator and Run/Steps are ignored.
	Parallel []string `yaml:"parallel" mapstructure:"parallel"`

	// Setup is a command that runs before the task's own, once per host however many
	// subtasks or shards the task has there. Useful for dependency installation, database
	// migrations, or other one-time setup. When it fails, nothing of the task runs on that host.
	Setup string `yaml:"setup,omitempty" mapstructure:"setup"`

	// FailFast stops parallel/dependency execution on first failure when true.
	FailFast bool `yaml:"fail_fast" mapstructure:"fail_fast"`

	// MaxParallel limits concurrent task execution. 0 means unlimited.
	// Only applies when Parallel or Shards is set.
	MaxParallel int `yaml:"max_parallel" mapstructure:"max_parallel"`

	// Timeout is the maximum duration for this task (e.g., "10m", "1h"),
	// counted from when its command starts. On a parallel task it bounds
	// each subtask, and on a depends task the whole run. A subtask's or
	// dependency's own timeout applies as well.
	Timeout string `yaml:"timeout" mapstructure:"timeout"`

	// Output controls how a parallel task's subtask output is displayed:
	// one of the TaskOutput* constants. CLI flags (--stream, --verbose,
	// --quiet) take precedence. Has no effect on non-parallel tasks.
	Output string `yaml:"output" mapstructure:"output"`

	// Exclusive makes the task wait for a host nobody uses, and keeps others off
	// it meanwhile. It only matters on hosts with more than one slot.
	// Subtasks and shards inherit it, and one exclusive dependency makes the
	// whole run exclusive.
	Exclusive bool `yaml:"exclusive,omitempty" mapstructure:"exclusive"`

	// ExclusiveWithArgs is whether an exclusive task stays so when args pick some
	// of its tests (see ArgsPickTests). Nil means yes.
	ExclusiveWithArgs *bool `yaml:"exclusive_with_args,omitempty" mapstructure:"exclusive_with_args"`

	// Require lists additional tools needed for this specific task.
	// Combined with project and host requirements.
	Require []string `yaml:"require,omitempty" mapstructure:"require"`

	// Pull lists files or patterns to download from remote after command execution.
	// Can be simple strings (patterns) or objects with src/dest fields.
	// Simple: pull: [coverage.xml, htmlcov/]
	// With destinations: pull: [{src: dist/*.whl, dest: ./artifacts/}]
	// On a task with shards, {shard} and {shards} work as in Run (see ShardPull).
	Pull []PullItem `yaml:"pull,omitempty" mapstructure:"pull"`

	// Shards splits a run of the whole task into this many commands and
	// spreads them over the hosts (see ShardRun). Arguments keep the run
	// whole unless ShardWithArgs or --shards N requests a split.
	// FailFast and MaxParallel apply to the shards.
	Shards int `yaml:"shards,omitempty" mapstructure:"shards"`

	// ShardWithArgs keeps the configured split when arguments don't filter tests.
	ShardWithArgs bool `yaml:"shard_with_args,omitempty" mapstructure:"shard_with_args"`

	// Replaces lists the local commands this task stands in for. 'rr hook'
	// stops a coding agent from running one of them on this machine and names
	// the task to run instead.
	// Simple: replaces: ["vitest run", "npm test"]
	// In one directory: replaces: [{command: vitest, in: apps/web}]
	Replaces []ReplacedCommand `yaml:"replaces,omitempty" mapstructure:"replaces"`

	// ForwardArgs appends extra CLI arguments to each subtask's run command.
	// Only valid for parallel tasks where all subtasks use a single run command (not steps).
	// Enables: rr test-backend -k bond  (forwards "-k bond" to each subtask)
	ForwardArgs bool `yaml:"forward_args" mapstructure:"forward_args"`
}

// TimeoutExitCode is a task's exit code when its timeout stops it, the one
// timeout(1) uses.
const TimeoutExitCode = 124

// TimeoutDuration parses the task's timeout: 0, no limit, when it has none.
// It returns an error when the value isn't a duration.
func (t *TaskConfig) TimeoutDuration() (time.Duration, error) {
	if t.Timeout == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(t.Timeout)
	if err != nil {
		return 0, fmt.Errorf("invalid timeout '%s', ignoring it: %w", t.Timeout, err)
	}
	return d, nil
}

// Valid values for TaskConfig.Output (parallel tasks only).
const (
	TaskOutputProgress = "progress"
	TaskOutputStream   = "stream"
	TaskOutputVerbose  = "verbose"
	TaskOutputQuiet    = "quiet"
)

// TaskOutputModes lists the valid TaskConfig.Output values.
var TaskOutputModes = []string{TaskOutputProgress, TaskOutputStream, TaskOutputVerbose, TaskOutputQuiet}

// IsValidTaskOutput reports whether s is a valid TaskConfig.Output value.
// The empty string (unset) is valid.
func IsValidTaskOutput(s string) bool {
	if s == "" {
		return true
	}
	for _, m := range TaskOutputModes {
		if s == m {
			return true
		}
	}
	return false
}

// DependencyItem represents a single dependency which can be either
// a simple task name (string) or a parallel group of tasks.
type DependencyItem struct {
	// Task is set when this is a simple task reference (from a string in YAML).
	Task string `yaml:"-"`

	// Parallel is set when this is a group of tasks to run concurrently.
	Parallel []string `yaml:"parallel,omitempty" mapstructure:"parallel"`
}

// PullItem represents a file or pattern to pull from the remote host.
// Can be a simple string (path/pattern pulled to current directory)
// or an object with src and dest fields.
type PullItem struct {
	// Src is the remote path or glob pattern to pull.
	// Set from string format or object format.
	Src string `yaml:"src,omitempty" mapstructure:"src"`

	// Dest is the local destination directory.
	// If empty, files are pulled to the current directory.
	Dest string `yaml:"dest,omitempty" mapstructure:"dest"`
}

// UnmarshalYAML handles both string and object dependency formats.
// String format: "lint" becomes DependencyItem{Task: "lint"}
// Object format: {parallel: [lint, typecheck]} becomes DependencyItem{Parallel: [lint, typecheck]}
func (d *DependencyItem) UnmarshalYAML(value *yaml.Node) error {
	// If it's a scalar (string), treat as a simple task name
	if value.Kind == yaml.ScalarNode {
		d.Task = value.Value
		return nil
	}

	// Otherwise, expect an object with "parallel" key
	type depItem DependencyItem
	return value.Decode((*depItem)(d))
}

// DependencyItemFromInterface converts a generic interface (from viper/mapstructure)
// to a DependencyItem. Handles both string and map formats.
// Returns an error if the input type is unsupported or contains invalid elements.
func DependencyItemFromInterface(v interface{}) (DependencyItem, error) {
	switch val := v.(type) {
	case string:
		return DependencyItem{Task: val}, nil
	case map[string]interface{}:
		d := DependencyItem{}
		parallel, ok := val["parallel"]
		if !ok {
			return DependencyItem{}, fmt.Errorf("dependency map must contain 'parallel' key")
		}
		switch p := parallel.(type) {
		case []interface{}:
			for i, item := range p {
				s, ok := item.(string)
				if !ok {
					return DependencyItem{}, fmt.Errorf("parallel[%d]: expected string, got %T", i, item)
				}
				d.Parallel = append(d.Parallel, s)
			}
		case []string:
			d.Parallel = p
		default:
			return DependencyItem{}, fmt.Errorf("parallel: expected array of strings, got %T", parallel)
		}
		return d, nil
	default:
		return DependencyItem{}, fmt.Errorf("dependency: expected string or map, got %T", v)
	}
}

// IsParallel returns true if this dependency is a parallel group.
func (d *DependencyItem) IsParallel() bool {
	return len(d.Parallel) > 0
}

// UnmarshalYAML handles both string and object pull item formats.
// String format: "coverage.xml" becomes PullItem{Src: "coverage.xml"}
// Object format: {src: "dist/*.whl", dest: "./artifacts/"} becomes PullItem{Src: "dist/*.whl", Dest: "./artifacts/"}
func (p *PullItem) UnmarshalYAML(value *yaml.Node) error {
	// If it's a scalar (string), treat as a simple source path
	if value.Kind == yaml.ScalarNode {
		if value.Value == "" {
			return fmt.Errorf("pull item cannot be empty")
		}
		p.Src = value.Value
		return nil
	}

	// Otherwise, expect an object with "src" and optionally "dest"
	type pullItem PullItem
	if err := value.Decode((*pullItem)(p)); err != nil {
		return err
	}
	if p.Src == "" {
		return fmt.Errorf("pull item must have 'src' field")
	}
	return nil
}

// PullItemFromInterface converts a generic interface (from viper/mapstructure)
// to a PullItem. Handles both string and map formats.
func PullItemFromInterface(v interface{}) (PullItem, error) {
	switch val := v.(type) {
	case string:
		if strings.TrimSpace(val) == "" {
			return PullItem{}, fmt.Errorf("pull item cannot be empty string")
		}
		return PullItem{Src: val}, nil
	case map[string]interface{}:
		p := PullItem{}
		if src, ok := val["src"]; ok {
			if s, ok := src.(string); ok {
				p.Src = s
			} else {
				return PullItem{}, fmt.Errorf("pull src: expected string, got %T", src)
			}
		}
		if dest, ok := val["dest"]; ok {
			if d, ok := dest.(string); ok {
				p.Dest = d
			} else {
				return PullItem{}, fmt.Errorf("pull dest: expected string, got %T", dest)
			}
		}
		if p.Src == "" {
			return PullItem{}, fmt.Errorf("pull item must have 'src' field")
		}
		return p, nil
	default:
		return PullItem{}, fmt.Errorf("pull item: expected string or map, got %T", v)
	}
}

// TaskNames returns all task names referenced by this dependency.
func (d *DependencyItem) TaskNames() []string {
	if d.Task != "" {
		return []string{d.Task}
	}
	return d.Parallel
}

// TaskStep is a single step in a multi-step task.
type TaskStep struct {
	// Name identifies this step in output.
	Name string `yaml:"name" mapstructure:"name"`

	// Run is the command to execute.
	Run string `yaml:"run" mapstructure:"run"`

	// OnFail controls behavior when step fails: "stop" (default) or "continue".
	OnFail string `yaml:"on_fail" mapstructure:"on_fail"`
}

// MonitorConfig controls the resource monitoring dashboard.
type MonitorConfig struct {
	// Interval between metric updates (e.g., "2s", "5s").
	Interval string `yaml:"interval" mapstructure:"interval"`

	// Timeout for per-host connection and collection (e.g., "8s", "10s").
	// Shorter timeouts provide faster feedback when hosts are unreachable.
	Timeout string `yaml:"timeout" mapstructure:"timeout"`

	// Thresholds for metric severity coloring.
	Thresholds ThresholdConfig `yaml:"thresholds" mapstructure:"thresholds"`

	// Exclude lists host names to exclude from the monitor dashboard.
	Exclude []string `yaml:"exclude" mapstructure:"exclude"`

	// Alerts controls threshold alerting (bell, card flash, command hook).
	Alerts AlertsConfig `yaml:"alerts" mapstructure:"alerts"`
}

// AlertsConfig controls threshold alerting in the monitor dashboard.
// An alert fires when a metric crosses its configured critical threshold and
// re-arms only after the metric falls back below the warning threshold.
type AlertsConfig struct {
	// Enabled turns threshold alerting on. Default false.
	Enabled bool `yaml:"enabled" mapstructure:"enabled"`

	// Bell rings the terminal bell when a new alert fires. Default true.
	Bell bool `yaml:"bell" mapstructure:"bell"`

	// Flash renders an alerting host's card border in the critical color.
	// Default true.
	Flash bool `yaml:"flash" mapstructure:"flash"`

	// Cooldown is the minimum time between re-fires for the same host and
	// metric (e.g., "60s", "5m"). Default "60s".
	Cooldown string `yaml:"cooldown" mapstructure:"cooldown"`

	// OnAlert is an optional local shell command run when an alert fires.
	// It receives RR_HOST, RR_METRIC, and RR_VALUE in its environment.
	OnAlert string `yaml:"on_alert" mapstructure:"on_alert"`
}

// ThresholdConfig defines warning and critical thresholds for metrics.
type ThresholdConfig struct {
	CPU ThresholdValues `yaml:"cpu" mapstructure:"cpu"`
	RAM ThresholdValues `yaml:"ram" mapstructure:"ram"`
	GPU ThresholdValues `yaml:"gpu" mapstructure:"gpu"`
}

// ThresholdValues contains the percentage thresholds for a metric type.
type ThresholdValues struct {
	// Warning threshold percentage (default 70).
	Warning int `yaml:"warning" mapstructure:"warning"`

	// Critical threshold percentage (default 90).
	Critical int `yaml:"critical" mapstructure:"critical"`
}

// LogsConfig controls log file retention for parallel task execution.
type LogsConfig struct {
	// Dir is the directory where log files are stored.
	// Default: ~/.rr/logs
	Dir string `yaml:"dir" mapstructure:"dir"`

	// KeepRuns is the number of recent runs to keep logs for, by task name. Runs
	// that ended less than an hour ago are kept whatever their number.
	// Default: 10. Set to 0 to disable run-based cleanup.
	KeepRuns int `yaml:"keep_runs" mapstructure:"keep_runs"`

	// KeepDays is the number of days to keep logs.
	// Default: 0 (disabled). When set, logs older than this are deleted.
	KeepDays int `yaml:"keep_days" mapstructure:"keep_days"`

	// MaxSizeMB is the maximum total size of logs in megabytes.
	// Default: 0 (disabled). When set, oldest logs are deleted to stay under limit.
	MaxSizeMB int `yaml:"max_size_mb" mapstructure:"max_size_mb"`
}

// DefaultGlobalConfig returns a GlobalConfig with sensible defaults.
func DefaultGlobalConfig() *GlobalConfig {
	return &GlobalConfig{
		Version: CurrentGlobalConfigVersion,
		Hosts:   make(map[string]Host),
		Defaults: GlobalDefaults{
			ProbeTimeout:  2 * time.Second,
			LocalFallback: LocalFallbackNever,
		},
		Logs: LogsConfig{
			Dir:      "~/.rr/logs",
			KeepRuns: 10,
		},
	}
}

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		Version: CurrentConfigVersion,
		Host:    "",
		Sync: SyncConfig{
			RespectGitignore: true,
			// Bare patterns (no trailing slash) for .git, .venv, and
			// node_modules: in git worktrees .git is a FILE and
			// node_modules may be a symlink. Dir-only patterns miss those
			// and rsync then fails replacing a remote dir with a file
			// (partial transfer, exit 23).
			Exclude: []string{
				".git",
				".venv",
				"__pycache__/",
				"*.pyc",
				"node_modules",
				".mypy_cache/",
				".pytest_cache/",
				".ruff_cache/",
				".DS_Store",
				"*.log",
				".claude/",
				".cursor/",
				".aider/",
				".copilot/",
			},
			Preserve: []string{
				".venv/",
				"node_modules/",
				"data/",
				".cache/",
			},
			Flags: []string{},
			Invalidations: []LockfileInvalidation{
				{Lockfile: "bun.lock", Dirs: []string{"node_modules/"}},
				{Lockfile: "package-lock.json", Dirs: []string{"node_modules/"}},
				{Lockfile: "yarn.lock", Dirs: []string{"node_modules/"}},
				{Lockfile: "pnpm-lock.yaml", Dirs: []string{"node_modules/"}},
				{Lockfile: "poetry.lock", Dirs: []string{".venv/"}},
				{Lockfile: "Pipfile.lock", Dirs: []string{".venv/"}},
			},
		},
		Lock: LockConfig{
			Enabled:     true,
			Timeout:     5 * time.Minute,
			WaitTimeout: 5 * time.Minute,
			Stale:       90 * time.Second,
			Dir:         "/tmp/rr-locks",
		},
		Tasks: make(map[string]TaskConfig),
		Monitor: MonitorConfig{
			Interval: "1s",
			Timeout:  "8s",
			Thresholds: ThresholdConfig{
				CPU: ThresholdValues{Warning: 70, Critical: 90},
				RAM: ThresholdValues{Warning: 70, Critical: 90},
				GPU: ThresholdValues{Warning: 70, Critical: 90},
			},
			Exclude: []string{},
			Alerts: AlertsConfig{
				Enabled:  false,
				Bell:     true,
				Flash:    true,
				Cooldown: "60s",
			},
		},
	}
}

// IsParallelTask returns true if the task is configured to run subtasks in parallel.
func IsParallelTask(task *TaskConfig) bool {
	return len(task.Parallel) > 0
}

// HasDependencies returns true if the task has dependencies that must run first.
func HasDependencies(task *TaskConfig) bool {
	return len(task.Depends) > 0
}
