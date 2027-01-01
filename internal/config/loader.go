package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/util"
	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

const (
	// ConfigFileName is the default config file name.
	ConfigFileName = ".rr.yaml"
	// GlobalConfigDir is the directory for global config (~/.rr/).
	GlobalConfigDir = ".rr"
	// GlobalConfigFile is the global config file name.
	GlobalConfigFile = "config.yaml"
)

// Load reads project config from the specified path.
func Load(path string) (*Config, error) {
	// ${PROJECT} describes the project from here on, even if its config turns
	// out to be broken: rr doctor still shows where that project syncs.
	setProjectRoot(filepath.Dir(path))

	raw, err := readConfigFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.WrapWithCode(err, errors.ErrConfigNotFound,
				"Can't find the config file",
				"Looks like you haven't set up shop here yet. Run 'rr init' to get started.")
		}
		return nil, errors.WrapWithCode(err, errors.ErrConfig,
			"Couldn't read the config file "+path,
			"If the cause names a line, fix the YAML on or just after it. Otherwise check that you can read the file.")
	}

	cfg, err := parseConfig(raw, path)
	if err != nil {
		return nil, err
	}

	// Apply the project's worktree-isolation preference (on by default) so
	// ${PROJECT} expansion reflects it from here on. Every entry point that
	// loads a project config picks this up without extra wiring.
	isolation := cfg.Sync.WorktreeIsolation
	SetWorktreeIsolation(isolation == nil || *isolation)

	return cfg, nil
}

// GlobalConfigPath returns the path to the global config file.
func GlobalConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.WrapWithCode(err, errors.ErrConfig,
			"Can't find your home directory",
			"This is unusual - check your environment.")
	}
	return filepath.Join(home, GlobalConfigDir, GlobalConfigFile), nil
}

// EnsureGlobalConfigDir creates ~/.rr/ if it doesn't exist.
func EnsureGlobalConfigDir() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return errors.WrapWithCode(err, errors.ErrConfig,
			"Can't find your home directory",
			"This is unusual - check your environment.")
	}

	dir := filepath.Join(home, GlobalConfigDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return errors.WrapWithCode(err, errors.ErrConfig,
			"Can't create global config directory "+dir,
			"Check your permissions.")
	}
	return nil
}

// LoadGlobal reads global config from ~/.rr/config.yaml.
// Returns default global config if file doesn't exist.
func LoadGlobal() (*GlobalConfig, error) {
	path, err := GlobalConfigPath()
	if err != nil {
		return nil, err
	}

	// Check if file exists
	if _, err := os.Stat(path); os.IsNotExist(err) {
		// Return defaults if no global config exists yet
		return DefaultGlobalConfig(), nil
	}

	raw, err := readConfigFile(path)
	if err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrConfig,
			"Couldn't read the global config "+path,
			"If the cause names a line, fix the YAML on or just after it. Otherwise check that you can read the file.")
	}

	return parseGlobalConfig(raw, path)
}

// SaveGlobal writes global config to ~/.rr/config.yaml.
func SaveGlobal(cfg *GlobalConfig) error {
	if err := EnsureGlobalConfigDir(); err != nil {
		return err
	}

	path, err := GlobalConfigPath()
	if err != nil {
		return err
	}

	v := viper.New()
	v.Set("version", cfg.Version)
	v.Set("hosts", cfg.Hosts)
	v.Set("defaults", cfg.Defaults)

	if err := v.WriteConfigAs(path); err != nil {
		return errors.WrapWithCode(err, errors.ErrConfig,
			"Can't save global config to "+path,
			"Check your permissions.")
	}

	return nil
}

// readConfigFile reads a YAML config file into a generic map.
//
// It uses yaml.v3 directly rather than viper: viper lowercases every map key
// and splits keys on dots, which mangles env var names (FOO -> foo), task
// names, and host names, all of which are case-sensitive and may contain dots.
func readConfigFile(path string) (map[string]interface{}, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// decodeConfig decodes a raw config map onto out, which holds the defaults.
// Keys absent from raw keep their default values. md records keys that
// matched no field so they can be reported as unknown.
func decodeConfig(raw map[string]interface{}, out interface{}, md *mapstructure.Metadata, hook mapstructure.DecodeHookFunc) error {
	dec, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		DecodeHook:       hook,
		WeaklyTypedInput: true,
		Metadata:         md,
		Result:           out,
	})
	if err != nil {
		return err
	}
	return dec.Decode(raw)
}

// parseGlobalConfig converts a raw config map to a GlobalConfig struct.
func parseGlobalConfig(raw map[string]interface{}, path string) (*GlobalConfig, error) {
	cfg := DefaultGlobalConfig()

	var md mapstructure.Metadata
	if err := decodeConfig(raw, cfg, &md, mapstructure.ComposeDecodeHookFunc(
		mapstructure.StringToTimeDurationHookFunc(),
		mapstructure.StringToSliceHookFunc(","),
		localFallbackModeDecodeHook(),
		hostSlotsDecodeHook(),
	)); err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrConfig,
			"Global config has some issues",
			"Check the YAML syntax in "+path+" - something's not parsing right.")
	}

	cfg.Warnings = unknownKeyWarnings(md.Unused, path)

	// NOTE: host Dir values keep their ${PROJECT}/${HOME} variables here.
	// Expansion happens at use sites (sync, exec, doctor, display) so that
	// project-level settings loaded later - notably sync.worktree_isolation,
	// which changes what ${PROJECT} expands to - are honored.

	return cfg, nil
}

// absConfigPath makes an existing config path absolute. filepath.Abs drops
// "link/.." without looking at the disk, but outside Windows the OS goes to the
// parent of link's target, so a directory with ".." in it is resolved first.
func absConfigPath(path string) (string, error) {
	if dir, file := filepath.Split(path); runtime.GOOS != "windows" && strings.Contains(dir, "..") {
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", err
		}
		path = filepath.Join(resolved, file)
	}
	return filepath.Abs(path)
}

// Find locates the project config file using the search order:
// 1. Explicit path (from --config flag)
// 2. .rr.yaml in current directory
// 3. .rr.yaml in parent directories (stops at git root or home)
//
// Returns the absolute path to the config file, or empty string if not found. When
// the search stops at the git top level and a .rr.yaml above it sits inside
// an enclosing checkout, that file belongs to another checkout, and Find
// returns an ErrConfigNotFound error naming it instead of an empty path.
// Note: Global config (~/.rr/config.yaml) is loaded separately via LoadGlobal().
func Find(explicit string) (string, error) {
	// 1. Explicit path takes precedence
	if explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			if os.IsNotExist(err) {
				return "", errors.WrapWithCode(err, errors.ErrConfigNotFound,
					"Can't find config file at "+explicit,
					"Double-check that path - it doesn't seem to exist.")
			}
			return "", errors.WrapWithCode(err, errors.ErrConfig,
				"Can't access config file at "+explicit,
				"Looks like a permissions issue. Check you have read access.")
		}
		// The project root is derived from this path and used as the working
		// directory of commands, which do not start where rr was invoked.
		abs, err := absConfigPath(explicit)
		if err != nil {
			return "", errors.WrapWithCode(err, errors.ErrConfig,
				"Can't figure out what directory you're in",
				"This is unusual - check your directory permissions.")
		}
		return abs, nil
	}

	// 2. Current directory
	cwd, err := os.Getwd()
	if err != nil {
		return "", errors.WrapWithCode(err, errors.ErrConfig,
			"Can't figure out what directory you're in",
			"This is unusual - check your directory permissions.")
	}

	localConfig := filepath.Join(cwd, ConfigFileName)
	if _, err := os.Stat(localConfig); err == nil {
		return localConfig, nil
	}

	// 3. Walk up to parent directories, stopping at the git top level
	// (a .git dir, or the .git file of a linked worktree or submodule).
	home, _ := os.UserHomeDir()
	dir := cwd
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return "", configAboveCheckout(dir, home)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			// Reached filesystem root
			break
		}
		if home != "" && parent == home {
			// Don't go above home directory
			break
		}
		dir = parent

		configPath := filepath.Join(dir, ConfigFileName)
		if _, err := os.Stat(configPath); err == nil {
			return configPath, nil
		}
	}

	return "", nil
}

// configAboveCheckout is called when the search for .rr.yaml stops at the
// git top level topLevel without finding one. A .rr.yaml further up that
// sits inside an enclosing checkout belongs to that checkout (typically the
// main checkout around a worktree created inside it); using it would make
// that checkout the project root, so a local host would run its code and a
// remote host would sync it. That is reported as not found, naming the
// skipped file, rather than silently loaded or silently ignored. Returns
// nil when there's no .rr.yaml above, or when the nearest one isn't in a
// checkout (a plain directory of repos, like ~/code/.rr.yaml over
// ~/code/foo): it was never this repo's config, so the repo has none.
func configAboveCheckout(topLevel, home string) error {
	dir := topLevel
	for {
		parent := filepath.Dir(dir)
		if parent == dir || (home != "" && parent == home) {
			return nil
		}
		dir = parent
		above := filepath.Join(dir, ConfigFileName)
		if _, err := os.Stat(above); err == nil {
			// Any .rr.yaml further up would be under the same ancestors,
			// so the nearest one decides.
			if !inCheckout(dir, home) {
				return nil
			}
			return errors.New(errors.ErrConfigNotFound,
				fmt.Sprintf("No .rr.yaml in this checkout (%s). Found %s above it, but didn't use it: it belongs to another checkout, and rr would run that checkout's code instead of this one's.", topLevel, above),
				fmt.Sprintf("Commit .rr.yaml to this branch, or copy it into this checkout: cp %s %s/", above, topLevel))
		}
	}
}

// inCheckout reports whether dir, or a directory above it, has a .git (a
// dir, or the file of a linked worktree or submodule). Like the config
// search, it stops below home, so a home directory kept under git (dotfiles)
// doesn't make every directory in it a checkout.
func inCheckout(dir, home string) bool {
	for {
		if home != "" && dir == home {
			return false
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// ConfigSource indicates where configuration was loaded from.
type ConfigSource int

const (
	// GlobalOnly means only global config was found.
	GlobalOnly ConfigSource = iota
	// ProjectOnly means only project config was found (global defaults used).
	ProjectOnly
	// Both means both global and project configs were found.
	Both
)

// ResolvedConfig contains both global and project configuration.
type ResolvedConfig struct {
	Global      *GlobalConfig
	Project     *Config
	Source      ConfigSource
	ProjectRoot string // Directory containing .rr.yaml (empty if no project config)
}

// LoadResolved loads both global and project configuration.
// Global config is always loaded (or defaults used).
// Project config is loaded if found (explicit path or search).
func LoadResolved(explicitPath string) (*ResolvedConfig, error) {
	resolved := &ResolvedConfig{}

	// Always load global config
	global, err := LoadGlobal()
	if err != nil {
		return nil, err
	}
	resolved.Global = global

	// Find project config
	projectPath, err := Find(explicitPath)
	if err != nil {
		return nil, err
	}

	// Determine source and load project config
	if projectPath == "" {
		// No project config found
		setProjectRoot("")
		SetWorktreeIsolation(true)
		resolved.Project = DefaultConfig()
		resolved.Source = GlobalOnly
	} else {
		// Load project config
		project, err := Load(projectPath)
		if err != nil {
			return nil, err
		}
		resolved.Project = project
		resolved.ProjectRoot = filepath.Dir(projectPath)

		// Check if global config has hosts (file existed and was non-empty)
		if len(global.Hosts) > 0 {
			resolved.Source = Both
		} else {
			resolved.Source = ProjectOnly
		}
	}

	return resolved, nil
}

// ResolveHosts determines which hosts to use based on resolution order:
// 1. preferred (from --host flag) - single host
// 2. project.Hosts (from .rr.yaml hosts field) - multiple hosts
// 3. project.Host (from .rr.yaml host field) - single host (backwards compat)
// 4. If local_fallback is enabled and no hosts specified in project, return empty (local mode)
// 5. All global hosts (default behavior for load balancing)
//
// Returns list of host names and map of host configs.
// Empty hosts list with nil error indicates local-only mode.
func ResolveHosts(resolved *ResolvedConfig, preferred string) ([]string, map[string]Host, error) {
	if resolved.Global == nil {
		return nil, nil, errors.New(errors.ErrConfig,
			"Global config not loaded",
			"This is unexpected - try running the command again.")
	}

	localFallback := ResolveLocalFallback(resolved)

	// Check for hosts early, but allow empty if local_fallback is enabled
	if len(resolved.Global.Hosts) == 0 && !localFallback {
		// Provide contextual error based on whether a project config exists
		if resolved.Source == GlobalOnly {
			return nil, nil, errors.New(errors.ErrConfig,
				"No hosts configured and no project config found",
				"Either:\n  - Run 'rr init' to create a project config\n  - Run 'rr host add' to configure hosts in ~/.rr/config.yaml")
		}
		return nil, nil, errors.New(errors.ErrConfig,
			"No hosts configured",
			"Add hosts to ~/.rr/config.yaml or run 'rr host add'.")
	}

	var hostNames []string

	// 1. Preferred from flag - single host
	if preferred != "" {
		hostNames = []string{preferred}
	}

	// 2. Project config hosts list (plural)
	if len(hostNames) == 0 && resolved.Project != nil && len(resolved.Project.Hosts) > 0 {
		hostNames = resolved.Project.Hosts
	}

	// 3. Project config host reference (singular, backwards compat)
	if len(hostNames) == 0 && resolved.Project != nil && resolved.Project.Host != "" {
		hostNames = []string{resolved.Project.Host}
	}

	// 4. If project explicitly sets local_fallback: true and doesn't specify hosts, run locally
	// This allows users to set local_fallback: true with no hosts to force local execution
	// Only triggers when PROJECT config has local_fallback (not just global), so existing
	// setups that rely on global hosts + global local_fallback continue to work.
	if len(hostNames) == 0 && ProjectLocalMode(resolved) {
		return []string{}, make(map[string]Host), nil
	}

	// 5. All global hosts (default - enables load balancing across everything)
	// Uses alphabetical order for deterministic behavior
	if len(hostNames) == 0 {
		for name := range resolved.Global.Hosts {
			hostNames = append(hostNames, name)
		}
		sort.Strings(hostNames)
	}

	// Validate all hosts exist and build config map
	hosts := make(map[string]Host)
	var available []string
	for name := range resolved.Global.Hosts {
		available = append(available, name)
	}

	for _, name := range hostNames {
		host, ok := resolved.Global.Hosts[name]
		if !ok {
			return nil, nil, errors.New(errors.ErrHostNotFound,
				"Host '"+name+"' not found in global config",
				"Available hosts: "+util.JoinOrNone(available)+". Check ~/.rr/config.yaml.")
		}
		if host.Local {
			host.Dir = localHostDir(resolved)
		}
		hosts[name] = host
	}

	return hostNames, hosts, nil
}

// localHostDir is where a local host runs: the project root, or the current
// directory when there's no project config (the same choice the workflow
// makes for its sync root). Commands cd into it like a remote host's dir.
func localHostDir(resolved *ResolvedConfig) string {
	return projectRootOrCwd(resolved.ProjectRoot)
}

// LocalHost returns the global config's host with local: true, its dir
// resolved as ResolveHosts resolves it, or an empty name when there's none.
// Validation allows at most one.
func LocalHost(resolved *ResolvedConfig) (string, Host) {
	if resolved == nil || resolved.Global == nil {
		return "", Host{}
	}
	for name := range resolved.Global.Hosts {
		if resolved.Global.Hosts[name].Local {
			h := resolved.Global.Hosts[name]
			h.Dir = localHostDir(resolved)
			return name, h
		}
	}
	return "", Host{}
}

// DefaultLocalHostDir is localHostDir for a caller without a resolved
// config: the dir of the .rr.yaml found from the current directory, or the
// current directory.
func DefaultLocalHostDir() string {
	root := ""
	if path, err := Find(""); err == nil && path != "" {
		root = filepath.Dir(path)
	}
	return projectRootOrCwd(root)
}

func projectRootOrCwd(root string) string {
	if root != "" {
		return root
	}
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}

// ProjectLocalMode reports whether the project runs locally by design: the
// project config enables local_fallback and lists no hosts. Only the project
// setting counts, so setups relying on global hosts plus a global
// local_fallback keep using their hosts. ResolveHosts returns no hosts in
// this mode (unless --host names one).
func ProjectLocalMode(resolved *ResolvedConfig) bool {
	if resolved == nil || resolved.Project == nil {
		return false
	}
	p := resolved.Project
	return p.LocalFallback != nil && p.LocalFallback.Enabled() && len(p.Hosts) == 0 && p.Host == ""
}

// ResolveHost determines which host to use based on resolution order.
// This is a convenience wrapper around ResolveHosts that returns only the first host.
// Used when a single host is needed (e.g., for display purposes).
func ResolveHost(resolved *ResolvedConfig, preferred string) (string, *Host, error) {
	names, hosts, err := ResolveHosts(resolved, preferred)
	if err != nil {
		return "", nil, err
	}
	if len(names) == 0 {
		return "", nil, errors.New(errors.ErrConfig,
			"No hosts configured",
			"Add hosts to ~/.rr/config.yaml or run 'rr host add'.")
	}
	host := hosts[names[0]]
	return names[0], &host, nil
}

// ResolveLocalFallbackMode determines the local fallback mode.
// Project config overrides global config when explicitly set.
func ResolveLocalFallbackMode(resolved *ResolvedConfig) LocalFallbackMode {
	// Project config takes precedence when explicitly set
	if resolved.Project != nil && resolved.Project.LocalFallback != nil && resolved.Project.LocalFallback.Valid() {
		return *resolved.Project.LocalFallback
	}
	// Fall back to global config
	if resolved.Global != nil && resolved.Global.Defaults.LocalFallback.Valid() {
		return resolved.Global.Defaults.LocalFallback
	}
	return LocalFallbackNever
}

// ResolveLocalFallback determines whether any local fallback is enabled.
// Kept for call sites that only need the boolean (e.g. the host selector's
// unreachable-hosts fallback, which applies in both non-never modes).
func ResolveLocalFallback(resolved *ResolvedConfig) bool {
	return ResolveLocalFallbackMode(resolved).Enabled()
}

// ResolveRewritePaths reports whether local-to-remote path rewriting is
// enabled. Project config overrides global config; the default is on.
func ResolveRewritePaths(resolved *ResolvedConfig) bool {
	if resolved.Project != nil && resolved.Project.RewritePaths != nil {
		return *resolved.Project.RewritePaths
	}
	if resolved.Global != nil && resolved.Global.Defaults.RewritePaths != nil {
		return *resolved.Global.Defaults.RewritePaths
	}
	return true
}

// PruneIdleAfter is how long a synced directory may go unused on a host before
// a sync removes it; 0 means never.
func PruneIdleAfter(resolved *ResolvedConfig) time.Duration {
	days := DefaultPruneIdleDays
	if resolved.Global != nil && resolved.Global.Defaults.PruneIdleDays != nil {
		days = *resolved.Global.Defaults.PruneIdleDays
	}
	return time.Duration(days) * 24 * time.Hour
}

// parseConfig converts a raw config map to our Config struct with defaults merged in.
func parseConfig(raw map[string]interface{}, path string) (*Config, error) {
	// Start with defaults
	cfg := DefaultConfig()

	// Decode with custom decoders for DependencyItem, PullItem and ReplacedCommand
	var md mapstructure.Metadata
	if err := decodeConfig(raw, cfg, &md, mapstructure.ComposeDecodeHookFunc(
		mapstructure.StringToTimeDurationHookFunc(),
		dependencyItemDecodeHook(),
		pullItemDecodeHook(),
		replacedCommandDecodeHook(),
		localFallbackModeDecodeHook(),
	)); err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrConfig,
			"Config file has some issues",
			"Check the YAML syntax in "+path+" - something's not parsing right.")
	}

	cfg.Warnings = projectWarnings(raw, cfg, md.Unused, path)
	applyDefaultHosts(cfg)

	return cfg, nil
}

// applyDefaultHosts gives defaults.hosts to every task with no hosts: of its
// own. An empty list (hosts: []) counts as its own, so it lifts the default.
// Parallel tasks are skipped: their subtasks are what run on a host, and each
// gets the default itself.
func applyDefaultHosts(cfg *Config) {
	if len(cfg.Defaults.Hosts) == 0 {
		return
	}
	for name := range cfg.Tasks {
		task := cfg.Tasks[name]
		if task.Hosts != nil || IsParallelTask(&task) {
			continue
		}
		task.Hosts = slices.Clone(cfg.Defaults.Hosts)
		cfg.Tasks[name] = task
	}
}

// dependencyItemDecodeHook returns a decode hook that handles DependencyItem
// from both string and map formats.
func dependencyItemDecodeHook() mapstructure.DecodeHookFunc {
	return func(from reflect.Type, to reflect.Type, data interface{}) (interface{}, error) {
		// Only handle conversion to DependencyItem
		if to != reflect.TypeOf(DependencyItem{}) {
			return data, nil
		}

		// Delegate to the shared conversion function for supported types
		if from.Kind() == reflect.String || from.Kind() == reflect.Map {
			return DependencyItemFromInterface(data)
		}

		return data, nil
	}
}

// localFallbackModeDecodeHook returns a decode hook that converts booleans
// and boolean-looking strings to LocalFallbackMode for backwards
// compatibility (true -> always, false -> never) and validates mode strings.
func localFallbackModeDecodeHook() mapstructure.DecodeHookFunc {
	return func(from reflect.Type, to reflect.Type, data interface{}) (interface{}, error) {
		if to != reflect.TypeOf(LocalFallbackMode("")) {
			return data, nil
		}

		switch v := data.(type) {
		case bool:
			if v {
				return LocalFallbackAlways, nil
			}
			return LocalFallbackNever, nil
		case string:
			s := strings.ToLower(strings.TrimSpace(v))
			switch s {
			case "true", "yes", "on":
				return LocalFallbackAlways, nil
			case "false", "no", "off":
				return LocalFallbackNever, nil
			}
			mode := LocalFallbackMode(s)
			if !mode.Valid() {
				return nil, fmt.Errorf("invalid local_fallback value %q: use never, on-unreachable, always, or a boolean", v)
			}
			return mode, nil
		}

		return data, nil
	}
}

// hostSlotsDecodeHook returns a decode hook that refuses a host whose slots
// isn't a whole number. The decoder would make 2 of 2.5 and 1 of true.
func hostSlotsDecodeHook() mapstructure.DecodeHookFunc {
	return func(_ reflect.Type, to reflect.Type, data interface{}) (interface{}, error) {
		settings, ok := data.(map[string]interface{})
		if !ok || to != reflect.TypeOf(Host{}) {
			return data, nil
		}
		for key, value := range settings {
			if strings.EqualFold(key, "slots") && !isWholeNumber(value) { // the decoder ignores case too
				if text, ok := value.(string); ok {
					value = strconv.Quote(text)
				}
				return nil, fmt.Errorf("slots is %v, but it needs to be a whole number, 1 or more", value)
			}
		}
		return data, nil
	}
}

// isWholeNumber reports whether a YAML value is one, quoted or not. Nil is an
// unset value, and passes.
func isWholeNumber(value interface{}) bool {
	switch v := value.(type) {
	case nil, int:
		return true
	case float64:
		return v == float64(int(v)) // not for .inf, or one too big for an int
	case string:
		_, err := strconv.ParseInt(v, 0, 0)
		return err == nil
	}
	return false
}

// pullItemDecodeHook returns a decode hook that handles PullItem
// from both string and map formats.
func pullItemDecodeHook() mapstructure.DecodeHookFunc {
	return func(from reflect.Type, to reflect.Type, data interface{}) (interface{}, error) {
		// Only handle conversion to PullItem
		if to != reflect.TypeOf(PullItem{}) {
			return data, nil
		}

		// Delegate to the shared conversion function for supported types
		if from.Kind() == reflect.String || from.Kind() == reflect.Map {
			return PullItemFromInterface(data)
		}

		return data, nil
	}
}
