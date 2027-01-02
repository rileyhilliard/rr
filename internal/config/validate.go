package config

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/util"
)

// ReservedTaskNames are command names that cannot be used as task names.
// It lives here (not in cli) because config must not import cli; a test in
// internal/cli walks the command tree to keep this list complete.
var ReservedTaskNames = map[string]bool{
	"run":        true,
	"exec":       true,
	"sync":       true,
	"prune":      true,
	"init":       true,
	"setup":      true,
	"status":     true,
	"monitor":    true,
	"doctor":     true,
	"help":       true,
	"version":    true,
	"completion": true,
	"update":     true,
	"host":       true,
	"unlock":     true,
	"tasks":      true,
	"pull":       true,
	"logs":       true,
	"provision":  true,
	"ps":         true,
	"locks":      true,
	"hook":       true,
}

// ValidationOption controls validation behavior.
type ValidationOption func(*validationContext)

type validationContext struct {
	// allowLocalTarget lets ValidateResolved pass with zero hosts, for runs
	// whose execution target is local (see AllowLocalTarget).
	allowLocalTarget bool
}

// AllowLocalTarget is a ValidateResolved option for runs whose execution
// target is local: an explicit --local, or project local mode (see
// ProjectLocalMode). It skips the "at least one host" requirement and the
// check that project host references exist, since no host is used. Global
// hosts that are defined are still validated, as is the project config.
// Validate ignores this option.
func AllowLocalTarget() ValidationOption {
	return func(ctx *validationContext) {
		ctx.allowLocalTarget = true
	}
}

// Validate checks the project config for errors and returns structured error messages.
func Validate(cfg *Config, opts ...ValidationOption) error {
	ctx := &validationContext{}
	for _, opt := range opts {
		opt(ctx)
	}

	// Check version
	if cfg.Version > CurrentConfigVersion {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("This config is from the future (version %d, but rr only knows up to %d)", cfg.Version, CurrentConfigVersion),
			"Grab the latest rr: https://github.com/rileyhilliard/rr/releases")
	}

	// Validate Host reference (if set) - should just be a name, no special chars
	if cfg.Host != "" {
		if err := validateHostReference(cfg.Host); err != nil {
			return err
		}
	}

	// Validate Hosts list (if set)
	if len(cfg.Hosts) > 0 {
		seen := make(map[string]bool)
		for _, h := range cfg.Hosts {
			if err := validateHostReference(h); err != nil {
				return err
			}
			if seen[h] {
				return errors.New(errors.ErrConfig,
					fmt.Sprintf("Duplicate host '%s' in hosts list", h),
					"Each host should only appear once in the hosts list.")
			}
			seen[h] = true
		}
	}

	if err := validateEnv("defaults.env", cfg.Defaults.Env); err != nil {
		return errors.WrapWithCode(err, errors.ErrConfig, err.Error(), "Check the 'defaults' section in your .rr.yaml.")
	}

	// Check for reserved task names
	for name := range cfg.Tasks {
		if ReservedTaskNames[name] {
			return errors.New(errors.ErrConfig,
				fmt.Sprintf("Can't use '%s' as a task name - that's a built-in command", name),
				fmt.Sprintf("Rename task '%s' in .rr.yaml, like 'my-%s' or 'do-%s'. Until then, none of the project's tasks can register.", name, name, name))
		}

		if err := validateTask(name, cfg.Tasks[name]); err != nil {
			return errors.WrapWithCode(err, errors.ErrConfig, err.Error(), "Check your task config in .rr.yaml.")
		}
	}

	if err := validateReplaces(cfg.Tasks); err != nil {
		return errors.WrapWithCode(err, errors.ErrConfig, err.Error(), "Check 'replaces' in your .rr.yaml.")
	}

	if err := validateInvalidations(cfg.Sync.Invalidations); err != nil {
		return errors.WrapWithCode(err, errors.ErrConfig, err.Error(), "List directories inside the project, like 'node_modules/', under 'sync.invalidations' in your .rr.yaml.")
	}

	// Validate lock config
	if err := validateLock(cfg.Lock); err != nil {
		return errors.WrapWithCode(err, errors.ErrConfig, err.Error(), "Check the 'lock' section in your .rr.yaml.")
	}

	// Validate monitor config (no hosts to validate against in project config)
	if err := validateMonitorConfig(cfg.Monitor); err != nil {
		return errors.WrapWithCode(err, errors.ErrConfig, err.Error(), "Check the 'monitor' section in your .rr.yaml.")
	}

	// Validate parallel task references (must come after individual task validation)
	if err := validateParallelTaskRefs(cfg); err != nil {
		return errors.WrapWithCode(err, errors.ErrConfig, err.Error(), "Check your parallel task configuration in .rr.yaml.")
	}

	// Validate project-level require list
	if err := validateRequireList("project", cfg.Require); err != nil {
		return errors.WrapWithCode(err, errors.ErrConfig, err.Error(), "Check the 'require' section in your .rr.yaml.")
	}

	// Validate dependency references and detect cycles
	if err := ValidateDependencyGraph(cfg); err != nil {
		return errors.WrapWithCode(err, errors.ErrConfig, err.Error(), "Check your task dependencies in .rr.yaml.")
	}

	// Validate local_fallback mode when set
	if cfg.LocalFallback != nil && !cfg.LocalFallback.Valid() {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("Invalid local_fallback value '%s'", *cfg.LocalFallback),
			"Use never, on-unreachable, always, or a boolean (true = always, false = never).")
	}

	return nil
}

// validateHostReference checks that a host reference is just a name (no special chars).
func validateHostReference(host string) error {
	// Host reference should be a simple name - no @ (user@host), no / (paths)
	if strings.Contains(host, "@") {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("Host reference '%s' looks like an SSH string, not a host name", host),
			"Use just the host name here. Configure SSH connection details in ~/.rr/config.yaml.")
	}
	if strings.Contains(host, "/") {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("Host reference '%s' contains a path separator", host),
			"Use just the host name here, not a path.")
	}
	return nil
}

// ValidateGlobal checks the global config for errors.
func ValidateGlobal(cfg *GlobalConfig) error {
	if cfg == nil {
		return errors.New(errors.ErrConfig,
			"Global config is nil",
			"This is unexpected - try reloading the configuration.")
	}

	// Check version
	if cfg.Version > CurrentGlobalConfigVersion {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("Global config is from the future (version %d, but rr only knows up to %d)", cfg.Version, CurrentGlobalConfigVersion),
			"Grab the latest rr: https://github.com/rileyhilliard/rr/releases")
	}

	// Validate each host
	var localHosts []string
	for name := range cfg.Hosts {
		if err := validateHost(name, cfg.Hosts[name]); err != nil {
			if rrErr, ok := err.(*errors.Error); ok {
				return rrErr // already carries its own suggestion
			}
			return errors.WrapWithCode(err, errors.ErrConfig, err.Error(), "Check your host config in ~/.rr/config.yaml.")
		}
		if cfg.Hosts[name].Local {
			localHosts = append(localHosts, name)
		}
	}
	// Local hosts all run in the same directory under the same lock, so a
	// second one adds nothing but confusion.
	if len(localHosts) > 1 {
		slices.Sort(localHosts)
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("only one host can be local, but %s all set 'local: true'", strings.Join(localHosts, ", ")),
			"Keep 'local: true' on one host in ~/.rr/config.yaml.")
	}

	// Validate local_fallback mode when set (empty means "use default")
	if cfg.Defaults.LocalFallback != "" && !cfg.Defaults.LocalFallback.Valid() {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("Invalid defaults.local_fallback value '%s'", cfg.Defaults.LocalFallback),
			"Use never, on-unreachable, always, or a boolean (true = always, false = never).")
	}

	return validatePruneIdleDays(cfg.Defaults.PruneIdleDays)
}

// maxPruneIdleDays keeps the limit well inside a time.Duration, which wraps
// around at about 106,000 days. A wrapped limit would make every directory
// look idle.
const maxPruneIdleDays = 36500

// validatePruneIdleDays checks defaults.prune_idle_days; nil means unset.
func validatePruneIdleDays(days *int) error {
	if days == nil || (*days >= 0 && *days <= maxPruneIdleDays) {
		return nil
	}
	return errors.New(errors.ErrConfig,
		fmt.Sprintf("defaults.prune_idle_days is %d, but it has to be between 0 and %d", *days, maxPruneIdleDays),
		"Set it in ~/.rr/config.yaml to a number of days, or to 0 to keep idle directories forever.")
}

// ValidateResolved checks the combined global and project configuration.
// Pass AllowLocalTarget() when the run executes locally so a machine with
// no hosts configured can still run.
func ValidateResolved(r *ResolvedConfig, opts ...ValidationOption) error {
	ctx := &validationContext{}
	for _, opt := range opts {
		opt(ctx)
	}

	if r == nil {
		return errors.New(errors.ErrConfig,
			"Resolved config is nil",
			"This is unexpected - try reloading the configuration.")
	}

	// Validate global config - must have at least one host
	if r.Global == nil {
		return errors.New(errors.ErrConfig,
			"Global config not loaded",
			"This is unexpected - try running the command again.")
	}

	if len(r.Global.Hosts) == 0 && !ctx.allowLocalTarget {
		return errors.New(errors.ErrConfig,
			"No hosts configured",
			"Add hosts to ~/.rr/config.yaml or run 'rr host add'.")
	}

	if err := ValidateGlobal(r.Global); err != nil {
		return err
	}

	// Validate project config if present
	if r.Project != nil {
		if err := Validate(r.Project); err != nil {
			return err
		}

		// A local run never uses the project's host references.
		if ctx.allowLocalTarget {
			return nil
		}

		// Validate project's Host reference exists in global (if set)
		if r.Project.Host != "" {
			if _, ok := r.Global.Hosts[r.Project.Host]; !ok {
				hostNames := getHostNames(r.Global.Hosts)
				return errors.New(errors.ErrHostNotFound,
					fmt.Sprintf("Project references host '%s' which doesn't exist in global config", r.Project.Host),
					fmt.Sprintf("Available hosts: %s. Add it to ~/.rr/config.yaml or change the host in .rr.yaml.", strings.Join(hostNames, ", ")))
			}
		}

		// Validate project's Hosts list references exist in global (if set)
		for _, h := range r.Project.Hosts {
			if _, ok := r.Global.Hosts[h]; !ok {
				hostNames := getHostNames(r.Global.Hosts)
				return errors.New(errors.ErrHostNotFound,
					fmt.Sprintf("Project references host '%s' which doesn't exist in global config", h),
					fmt.Sprintf("Available hosts: %s. Add it to ~/.rr/config.yaml or remove it from .rr.yaml.", strings.Join(hostNames, ", ")))
			}
		}

		// A typo in defaults.hosts would quietly shrink every task's choice.
		for _, h := range r.Project.Defaults.Hosts {
			if _, ok := r.Global.Hosts[h]; !ok {
				return errors.New(errors.ErrHostNotFound,
					fmt.Sprintf("'defaults.hosts' names host '%s' which doesn't exist in global config", h),
					fmt.Sprintf("Available hosts: %s. Add it to ~/.rr/config.yaml or remove it from 'defaults.hosts' in .rr.yaml.", strings.Join(getHostNames(r.Global.Hosts), ", ")))
			}
		}
	}

	return nil
}

// hostGOOS is the OS local hosts are validated against. Tests override it to
// cover Windows from any platform.
var hostGOOS = runtime.GOOS

// validateHost checks a single host configuration.
func validateHost(name string, host Host) error {
	// "local" is the name rr gives its local fallback connection, so a host
	// with that name can't be told apart from a fallback in output.
	if name == "local" {
		return errors.New(errors.ErrConfig,
			"A host can't be named 'local' - that name is reserved for rr's local fallback",
			"Rename it in ~/.rr/config.yaml (for example 'dev' or 'this-machine') and update any 'hosts:' lists that use it.")
	}
	if host.Local {
		return validateLocalHost(name, host)
	}

	if len(host.SSH) == 0 {
		return fmt.Errorf("host '%s' needs at least one SSH connection (like 'user@hostname')", name)
	}

	for i, ssh := range host.SSH {
		if strings.TrimSpace(ssh) == "" {
			return fmt.Errorf("host '%s' has an empty SSH entry at position %d", name, i)
		}
	}

	if host.Dir == "" {
		return fmt.Errorf("host '%s' needs a 'dir' - that's where your code will sync to", name)
	}

	if err := validateEnv(fmt.Sprintf("host '%s' env", name), host.Env); err != nil {
		return err
	}

	// Validate remote path (allows ~ for remote shell expansion). Host dirs
	// keep ${PROJECT}-style variables until use sites expand them, so
	// validate the expanded form; variables rr can't expand still surface.
	if err := validateRemotePath(name, "dir", ExpandRemote(host.Dir)); err != nil {
		return err
	}

	// Validate shell format if specified
	if host.Shell != "" {
		if err := validateShellFormat(name, host.Shell); err != nil {
			return err
		}
	}

	if err := validateSlots(name, host.Slots); err != nil {
		return err
	}
	if host.SlotCount() > 1 && slices.Contains(strings.Split(ExpandRemote(host.Dir), "/"), "..") {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("host '%s' has slots: %d and a '..' in its dir (%s)", name, *host.Slots, host.Dir),
			"Runs that share a host need directories of their own, and where '..' leads after a symlink depends on the command. Write the path without it.")
	}

	// Validate require list
	if err := validateRequireList(fmt.Sprintf("host '%s'", name), host.Require); err != nil {
		return err
	}

	return nil
}

// validateLocalHost checks a host with local: true. It has no SSH and no
// dir (it runs in the local project directory); the rest is validated as for
// a remote host.
func validateLocalHost(name string, host Host) error {
	if hostGOOS == "windows" {
		return fmt.Errorf("host '%s' sets 'local: true', which isn't supported on Windows - local hosts run commands through /bin/sh. Remove 'local: true' and use a remote host, or run rr from WSL", name)
	}
	if len(host.SSH) > 0 {
		return fmt.Errorf("host '%s' can't set both 'local: true' and 'ssh' - a local host runs on this machine without SSH", name)
	}
	if host.Dir != "" {
		return fmt.Errorf("host '%s' is local, so it runs in the project directory and can't set 'dir' - remove it", name)
	}
	if err := validateEnv(fmt.Sprintf("host '%s' env", name), host.Env); err != nil {
		return err
	}
	if host.Shell != "" {
		if err := validateShellFormat(name, host.Shell); err != nil {
			return err
		}
	}
	if err := validateSlots(name, host.Slots); err != nil {
		return err
	}
	return validateRequireList(fmt.Sprintf("host '%s'", name), host.Require)
}

// validateSlots checks that a host's slots is in range; nil means unset. An
// explicit 0 is refused because other tools read it as "off" or "unlimited".
func validateSlots(hostName string, slots *int) error {
	if slots == nil || ValidSlots(*slots) {
		return nil
	}
	return errors.New(errors.ErrConfig,
		fmt.Sprintf("host '%s' has slots: %d, but it needs to be a whole number from 1 to %d", hostName, *slots, MaxSlots),
		"In ~/.rr/config.yaml, "+slotsAdvice)
}

// validateRemotePath checks for common remote path configuration mistakes.
// Note: Tilde (~) is ALLOWED in remote paths - the remote shell expands it.
// Only ${VAR} variables should be expanded locally before sending to remote.
func validateRemotePath(hostName, fieldName, path string) error {
	// Check for unexpanded variables (these should be expanded locally)
	if strings.Contains(path, "${") {
		return fmt.Errorf("host '%s' has an unexpanded variable in %s: %s", hostName, fieldName, path)
	}

	// Note: ~ and relative paths are allowed for remote paths
	// The remote shell will handle tilde expansion
	// Relative paths are relative to SSH user's home directory

	return nil
}

// validateShellFormat checks that the shell configuration looks correct.
func validateShellFormat(hostName, shell string) error {
	// Shell should end with a command flag like "-c"
	parts := strings.Fields(shell)
	if len(parts) == 0 {
		return fmt.Errorf("host '%s' has an empty shell setting", hostName)
	}

	lastPart := parts[len(parts)-1]
	if !strings.HasPrefix(lastPart, "-") {
		return fmt.Errorf("host '%s' shell should end with a flag like '-c'. Got '%s' - try 'bash -l -c' or 'zsh -c'", hostName, shell)
	}

	return nil
}

// validateSteps checks that all steps in a task are valid.
func validateSteps(name string, steps []TaskStep) error {
	for i, step := range steps {
		if step.Run == "" {
			return fmt.Errorf("task '%s' step %d is missing the 'run' command", name, i+1)
		}
		if step.OnFail != "" && step.OnFail != "stop" && step.OnFail != "continue" {
			return fmt.Errorf("task '%s' step %d has on_fail='%s' but it needs to be 'stop' or 'continue'", name, i+1, step.OnFail)
		}
	}
	return nil
}

// validateTask checks a single task configuration.
func validateTask(name string, task TaskConfig) error {
	hasRun := task.Run != ""
	hasSteps := len(task.Steps) > 0
	hasParallel := len(task.Parallel) > 0
	hasDepends := len(task.Depends) > 0

	if !IsValidTaskOutput(task.Output) {
		return fmt.Errorf("task '%s' has output '%s' but it needs to be one of: %s", name, task.Output, strings.Join(TaskOutputModes, ", "))
	}

	if err := validateEnv(fmt.Sprintf("task '%s' env", name), task.Env); err != nil {
		return err
	}

	if err := validateExclusive(name, &task); err != nil {
		return err
	}
	if err := validateShards(name, task); err != nil {
		return err
	}

	// Parallel tasks are mutually exclusive with run and steps
	if hasParallel {
		if hasRun {
			return fmt.Errorf("task '%s' has both 'parallel' and 'run' - parallel tasks can't have a run command", name)
		}
		if hasSteps {
			return fmt.Errorf("task '%s' has both 'parallel' and 'steps' - parallel tasks can't have steps", name)
		}
		if hasDepends {
			return fmt.Errorf("task '%s' has both 'parallel' and 'depends' - parallel tasks can't have dependencies (use depends inside the subtasks instead)", name)
		}
		// Parallel-specific validation is done separately after all tasks are known
		return nil
	}

	// Tasks with dependencies can optionally have a run command or steps
	// (depends-only tasks just orchestrate their dependencies)
	if hasDepends {
		// Can have run, steps, or neither - but not both
		if hasRun && hasSteps {
			return fmt.Errorf("task '%s' has both 'run' and 'steps' - pick one or the other", name)
		}
		return validateSteps(name, task.Steps)
	}

	// Non-parallel, non-depends tasks: must have either run or steps, not both
	if !hasRun && !hasSteps {
		return fmt.Errorf("task '%s' needs either 'run' (single command), 'steps' (multiple commands), 'parallel' (concurrent subtasks), or 'depends' (task dependencies)", name)
	}

	if hasRun && hasSteps {
		return fmt.Errorf("task '%s' has both 'run' and 'steps' - pick one or the other", name)
	}

	// Validate steps if present
	if err := validateSteps(name, task.Steps); err != nil {
		return err
	}

	// Validate task-level require list
	if err := validateRequireList(fmt.Sprintf("task '%s'", name), task.Require); err != nil {
		return err
	}

	return nil
}

// envNamePattern matches names the shell can export: letters, digits, and
// underscores, not starting with a digit.
var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// validateEnv rejects env entries that would break the export rr builds
// from them (export NAME="value"). Keys end up unquoted, so a malformed key
// could also change what the command does. Values are double-quoted, so an
// unclosed ${ or $( would leave the whole command unparseable.
func validateEnv(context string, env map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if !envNamePattern.MatchString(name) {
			return fmt.Errorf("%s has an invalid variable name '%s': use letters, digits, and underscores, not starting with a digit", context, name)
		}
		if opener := unclosedExpansion(env[name]); opener != "" {
			return fmt.Errorf("%s value for '%s' has a %s that is never closed: close it, or write \\$ for a literal dollar sign", context, name, opener)
		}
	}
	return nil
}

// unclosedExpansion returns the innermost ${ or $( in an env value that is
// never closed ("${" or "$("), or "" when every one is. \$ is a literal
// dollar and opens nothing. Each expansion is matched by util.MatchExpansion,
// which reads it the way the shell reads the value ShellDoubleQuote builds:
// inside $( ), parentheses nest and quoted text is skipped, so $(echo ')')
// and $(echo "(") both count as closed.
func unclosedExpansion(v string) string {
	for i := 0; i < len(v); i++ {
		switch {
		case v[i] == '\\' && i+1 < len(v) && v[i+1] == '$':
			i++
		case v[i] == '$':
			end, unclosed := util.MatchExpansion(v, i)
			if unclosed != "" {
				return unclosed
			}
			if end > 0 {
				i = end - 1
			}
		}
	}
	return ""
}

// InvalidationPath is where dir, one of an invalidation's dirs, is in the
// project. A leading slash means the project root. Sync has to delete this path
// and not dir itself: "a/../b" is somewhere else when a is a symlink.
func InvalidationPath(dir string) string {
	return path.Clean(strings.TrimLeft(dir, "/"))
}

// validateInvalidations rejects a dir that isn't inside the project. A sync
// runs rm -rf on these on the host, so "" would delete the whole project and
// "../other" the directory next to it.
func validateInvalidations(invalidations []LockfileInvalidation) error {
	for _, inv := range invalidations {
		for _, dir := range inv.Dirs {
			clean := InvalidationPath(dir)
			if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
				return fmt.Errorf("the invalidation for '%s' lists '%s', which isn't a directory inside the project", inv.Lockfile, dir)
			}
		}
	}
	return nil
}

// minLockStale is two of a lock holder's heartbeats, which are 30s apart (see
// Lock.StartHeartbeat), so one that arrives late doesn't cost a run its lock.
const minLockStale = time.Minute

// validateLock checks lock configuration.
func validateLock(lock LockConfig) error {
	if lock.Timeout < 0 {
		return fmt.Errorf("lock.timeout can't be negative - that doesn't make sense")
	}
	if lock.Stale < 0 {
		return fmt.Errorf("lock.stale can't be negative - that doesn't make sense")
	}
	if lock.Enabled && lock.Stale > 0 && lock.Stale < minLockStale {
		return fmt.Errorf("lock.stale is %s, but a run only refreshes its lock every 30s, so another run could take the host while its command still runs - use at least 1m (the default is 90s), or 0 to never take over a silent run's lock", lock.Stale)
	}
	return nil
}

// validateMonitorConfig checks monitor configuration without host validation.
// Used for project config where hosts are defined separately in global config.
func validateMonitorConfig(monitor MonitorConfig) error {
	// Validate interval format if specified
	if monitor.Interval != "" {
		if _, err := time.ParseDuration(monitor.Interval); err != nil {
			return fmt.Errorf("monitor.interval '%s' doesn't look like a valid duration - try something like '2s', '5s', or '1m'", monitor.Interval)
		}
	}

	// Validate timeout format if specified
	if monitor.Timeout != "" {
		if _, err := time.ParseDuration(monitor.Timeout); err != nil {
			return fmt.Errorf("monitor.timeout '%s' doesn't look like a valid duration - try something like '8s' or '15s'", monitor.Timeout)
		}
	}

	// Validate thresholds
	if err := validateThresholds("cpu", monitor.Thresholds.CPU); err != nil {
		return err
	}
	if err := validateThresholds("ram", monitor.Thresholds.RAM); err != nil {
		return err
	}
	if err := validateThresholds("gpu", monitor.Thresholds.GPU); err != nil {
		return err
	}

	// Validate exclude entries aren't empty (can't validate against hosts here)
	for _, excluded := range monitor.Exclude {
		if strings.TrimSpace(excluded) == "" {
			return fmt.Errorf("monitor.exclude has an empty entry - remove it or add a host name")
		}
	}

	if err := validateAlerts(monitor.Alerts); err != nil {
		return err
	}

	return nil
}

// validateAlerts checks the monitor alerts configuration.
// on_alert is free-form (it runs through 'sh -c'), so only the cooldown is
// checked for shape.
func validateAlerts(alerts AlertsConfig) error {
	if alerts.Cooldown == "" {
		return nil
	}

	cooldown, err := time.ParseDuration(alerts.Cooldown)
	if err != nil {
		return fmt.Errorf("monitor.alerts.cooldown '%s' doesn't look like a valid duration - try something like '60s' or '5m'", alerts.Cooldown)
	}
	if cooldown < 0 {
		return fmt.Errorf("monitor.alerts.cooldown can't be negative (got '%s') - use '0s' to re-fire on every crossing", alerts.Cooldown)
	}

	return nil
}

// validateThresholds checks a threshold configuration for a single metric type.
func validateThresholds(name string, thresh ThresholdValues) error {
	// Only validate if non-zero (0 means use default)
	if thresh.Warning < 0 || thresh.Warning > 100 {
		return fmt.Errorf("monitor.thresholds.%s.warning needs to be 0-100 (got %d)", name, thresh.Warning)
	}
	if thresh.Critical < 0 || thresh.Critical > 100 {
		return fmt.Errorf("monitor.thresholds.%s.critical needs to be 0-100 (got %d)", name, thresh.Critical)
	}
	// Warning should be less than critical (if both are non-zero)
	if thresh.Warning > 0 && thresh.Critical > 0 && thresh.Warning >= thresh.Critical {
		return fmt.Errorf("monitor.thresholds.%s.warning (%d%%) is higher than critical (%d%%) - should be the other way around", name, thresh.Warning, thresh.Critical)
	}
	return nil
}

// getHostNames returns a sorted list of host names.
func getHostNames(hosts map[string]Host) []string {
	names := make([]string, 0, len(hosts))
	for name := range hosts {
		names = append(names, name)
	}
	return names
}

// IsReservedTaskName checks if a name is reserved.
func IsReservedTaskName(name string) bool {
	return ReservedTaskNames[name]
}

// ValidateParallelTasks validates parallel task references after individual tasks are validated.
// This checks:
// - All referenced tasks exist
// - No circular references (task A -> task B -> task A)
// Nested parallel tasks ARE allowed - they get flattened at execution time.
func ValidateParallelTasks(cfg *Config) error {
	if cfg == nil || cfg.Tasks == nil {
		return nil
	}

	for name := range cfg.Tasks {
		task := cfg.Tasks[name]
		if len(task.Parallel) == 0 {
			continue
		}

		// Check each referenced task exists
		for _, ref := range task.Parallel {
			_, ok := cfg.Tasks[ref]
			if !ok {
				available := getTaskNames(cfg.Tasks)
				return fmt.Errorf("parallel task '%s' references non-existent task '%s'. Available tasks: %s",
					name, ref, strings.Join(available, ", "))
			}

			// No self-reference (direct)
			if ref == name {
				return fmt.Errorf("parallel task '%s' can't reference itself", name)
			}
		}

		// Check for cycles in parallel task references
		if err := detectParallelCycle(name, cfg.Tasks); err != nil {
			return err
		}
	}

	return nil
}

// detectParallelCycle detects circular references in parallel task definitions.
// Uses DFS to find cycles like: A -> B -> C -> A
func detectParallelCycle(startTask string, tasks map[string]TaskConfig) error {
	visited := make(map[string]bool)
	inStack := make(map[string]bool)
	var path []string

	var dfs func(taskName string) error
	dfs = func(taskName string) error {
		if inStack[taskName] {
			// Found a cycle - build the cycle path for the error message
			cycleStart := -1
			for i, p := range path {
				if p == taskName {
					cycleStart = i
					break
				}
			}
			cyclePath := make([]string, len(path[cycleStart:])+1)
			copy(cyclePath, path[cycleStart:])
			cyclePath[len(cyclePath)-1] = taskName
			return fmt.Errorf("circular reference in parallel tasks: %s", strings.Join(cyclePath, " -> "))
		}

		if visited[taskName] {
			return nil
		}

		task, ok := tasks[taskName]
		if !ok {
			return nil // Task doesn't exist - caught elsewhere
		}

		// Only traverse parallel references
		if len(task.Parallel) == 0 {
			return nil
		}

		visited[taskName] = true
		inStack[taskName] = true
		path = append(path, taskName)

		for _, ref := range task.Parallel {
			if err := dfs(ref); err != nil {
				return err
			}
		}

		inStack[taskName] = false
		path = path[:len(path)-1]
		return nil
	}

	return dfs(startTask)
}

// FlattenParallelTasks is FlattenSubtasks for callers that only need the names.
func FlattenParallelTasks(taskName string, tasks map[string]TaskConfig) ([]string, error) {
	subtasks, err := FlattenSubtasks(taskName, tasks)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(subtasks))
	for i, subtask := range subtasks {
		names[i] = subtask.Name
	}
	return names, nil
}

// FlattenSubtasks expands nested parallel task references into a flat list.
// Given a parallel task that references other parallel tasks, this returns
// the final list of executable (non-parallel) tasks.
//
// Tasks are expanded exactly as listed - if a task appears multiple times,
// it will appear multiple times in the result. This allows running the same
// task multiple times (e.g., for flake detection across parallel workers).
//
// Example:
//
//	test-opendata: {parallel: [test-opendata-1, test-opendata-2]}
//	test-backend: {parallel: [test-backend-1, test-backend-2]}
//	test: {parallel: [test-opendata, test-backend, test-frontend]}
//
// FlattenSubtasks("test", tasks) returns:
// [test-opendata-1, test-opendata-2, test-backend-1, test-backend-2, test-frontend]
func FlattenSubtasks(taskName string, tasks map[string]TaskConfig) ([]Subtask, error) {
	task, ok := tasks[taskName]
	if !ok {
		return nil, fmt.Errorf("task '%s' not found", taskName)
	}

	if len(task.Parallel) == 0 {
		return nil, fmt.Errorf("task '%s' is not a parallel task", taskName)
	}

	// Track tasks in current path for cycle detection
	inPath := make(map[string]bool)
	var result []Subtask

	// around is what the groups around a task say about it.
	var expand func(name string, around Subtask) error
	expand = func(name string, around Subtask) error {
		if inPath[name] {
			return fmt.Errorf("circular reference detected at task '%s'", name)
		}
		inPath[name] = true
		defer func() { inPath[name] = false }()

		t, ok := tasks[name]
		if !ok {
			return fmt.Errorf("referenced task '%s' not found", name)
		}

		if len(t.Parallel) > 0 {
			// This is a parallel task - recursively expand its references
			for _, ref := range t.Parallel {
				if err := expand(ref, around.within(&t)); err != nil {
					return err
				}
			}
		} else {
			// This is an executable task - add to result
			subtask := around.within(&t)
			subtask.Name = name
			subtask.Exclusive = subtask.Exclusive || RunIsExclusive(tasks, name)
			result = append(result, subtask)
		}
		return nil
	}

	for _, ref := range task.Parallel {
		if err := expand(ref, Subtask{}.within(&task)); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// validateParallelTaskRefs is called from Validate to check parallel task references.
func validateParallelTaskRefs(cfg *Config) error {
	return ValidateParallelTasks(cfg)
}

// validateRequireList checks that a require list has no empty entries.
func validateRequireList(context string, reqs []string) error {
	for i, req := range reqs {
		if strings.TrimSpace(req) == "" {
			return fmt.Errorf("%s has an empty require entry at position %d", context, i+1)
		}
	}
	return nil
}

// ValidateDependencyGraph validates task dependency references and detects cycles.
// It checks:
// - All dependency references point to existing tasks
// - No self-references
// - No circular dependencies (A depends on B, B depends on A)
func ValidateDependencyGraph(cfg *Config) error {
	if cfg == nil || cfg.Tasks == nil {
		return nil
	}

	// First pass: validate all dependency references exist
	for name := range cfg.Tasks {
		task := cfg.Tasks[name]
		if err := validateDependencies(name, task, cfg.Tasks); err != nil {
			return err
		}
	}

	// Second pass: detect circular dependencies using DFS
	visited := make(map[string]bool)
	inStack := make(map[string]bool)
	var path []string

	var detectCycle func(taskName string) error
	detectCycle = func(taskName string) error {
		if inStack[taskName] {
			// Found a cycle - build the cycle path for the error message
			cycleStart := -1
			for i, p := range path {
				if p == taskName {
					cycleStart = i
					break
				}
			}
			cyclePath := make([]string, len(path[cycleStart:])+1)
			copy(cyclePath, path[cycleStart:])
			cyclePath[len(cyclePath)-1] = taskName
			return fmt.Errorf("circular dependency detected: %s", strings.Join(cyclePath, " -> "))
		}

		if visited[taskName] {
			return nil
		}

		visited[taskName] = true
		inStack[taskName] = true
		path = append(path, taskName)

		task, ok := cfg.Tasks[taskName]
		if !ok {
			// Task doesn't exist - already caught in validateDependencies
			return nil
		}

		for _, dep := range task.Depends {
			for _, depName := range dep.TaskNames() {
				if err := detectCycle(depName); err != nil {
					return err
				}
			}
		}

		inStack[taskName] = false
		path = path[:len(path)-1]
		return nil
	}

	for name := range cfg.Tasks {
		// Reset per-traversal state but keep visited across iterations
		inStack = make(map[string]bool)
		path = nil
		if err := detectCycle(name); err != nil {
			return err
		}
	}

	return nil
}

// validateDependencies validates the dependency references for a single task.
func validateDependencies(taskName string, task TaskConfig, allTasks map[string]TaskConfig) error {
	for i, dep := range task.Depends {
		taskNames := dep.TaskNames()
		if len(taskNames) == 0 {
			return fmt.Errorf("task '%s' has an empty dependency at position %d", taskName, i+1)
		}

		for _, depName := range taskNames {
			// Check for self-reference
			if depName == taskName {
				return fmt.Errorf("task '%s' can't depend on itself", taskName)
			}

			// Check dependency exists
			if _, ok := allTasks[depName]; !ok {
				available := getTaskNames(allTasks)
				return fmt.Errorf("task '%s' depends on non-existent task '%s'. Available tasks: %s",
					taskName, depName, strings.Join(available, ", "))
			}
		}
	}
	return nil
}
