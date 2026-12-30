package cli

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/util"
)

const excludeHostFlag = "exclude-host"

func addExcludeHostFlag(cmd *cobra.Command, excluded *[]string) {
	cmd.Flags().StringSliceVar(excluded, excludeHostFlag, nil, "leave a host out of this run (can be repeated)")
}

// excludeFromRun takes the --exclude-host names out of resolved, which was loaded
// for this run only. Everything that picks a host works from resolved, so none
// of it can pick, dial or fall back to an excluded one. It fails when a name
// isn't a configured host, or when the other flags leave the run no host.
func excludeFromRun(resolved *config.ResolvedConfig, target execTarget, hostFlag, tagFlag string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	for _, name := range names {
		if _, ok := resolved.Global.Hosts[name]; !ok {
			known := slices.Sorted(maps.Keys(resolved.Global.Hosts))
			return errors.New(errors.ErrHostNotFound,
				fmt.Sprintf("Can't exclude host '%s': it isn't in the global config", name),
				"Available hosts: "+util.JoinOrNone(known)+". Check ~/.rr/config.yaml.")
		}
	}
	if slices.Contains(names, hostFlag) {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("--host and --exclude-host both name '%s'", hostFlag),
			"Drop one of them.")
	}
	isExcluded := func(name string) bool { return slices.Contains(names, name) }

	if target.local {
		if isExcluded(target.hostName) {
			return errors.New(errors.ErrConfig,
				fmt.Sprintf("--exclude-host names '%s', the only host this project runs on", target.hostName),
				"The project runs in local mode. Drop the flag, or pick another host with --host.")
		}
		return nil
	}

	order, hosts, err := config.ResolveHosts(resolved, hostFlag)
	if err != nil {
		return err
	}
	// A tag that no host has is reported later, with the tags there are.
	if tagFlag != "" && anyHostTagged(hosts, tagFlag) {
		order = slices.DeleteFunc(slices.Clone(order), func(name string) bool {
			return !slices.Contains(hosts[name].Tags, tagFlag)
		})
	}
	if len(order) > 0 && !slices.ContainsFunc(order, func(name string) bool { return !isExcluded(name) }) {
		return errors.New(errors.ErrConfig,
			fmt.Sprintf("--exclude-host leaves no host to run on: %s", strings.Join(order, ", ")),
			"Keep at least one of them, or use --local without --exclude-host to run on this machine.")
	}

	// Falling back to this machine would use the local host after all.
	if name, _ := config.LocalHost(resolved); isExcluded(name) {
		never := config.LocalFallbackNever
		project := *resolved.Project
		project.LocalFallback = &never
		resolved.Project = &project
	}
	global := *resolved.Global
	global.Hosts = maps.Clone(global.Hosts)
	maps.DeleteFunc(global.Hosts, func(name string, _ config.Host) bool { return isExcluded(name) })
	resolved.Global = &global
	project := *resolved.Project
	project.Hosts = slices.DeleteFunc(slices.Clone(project.Hosts), isExcluded)
	resolved.Project = &project
	return nil
}

// checkPinAfterExclusion refuses a pinned task when --exclude-host left none of
// its hosts, before rr connects anywhere. A host picked with --host is checked
// against the pin on its own, and parallel subtasks have checkSubtaskHosts.
func checkPinAfterExclusion(resolved *config.ResolvedConfig, target execTarget, taskName, hostFlag string, excluded []string) error {
	task, pinned := pinnedTask(resolved, taskName)
	if len(excluded) == 0 || !pinned || target.local || hostFlag != "" {
		return nil
	}
	order, _, err := config.ResolveHosts(resolved, "")
	if err != nil {
		return err
	}
	if slices.ContainsFunc(order, func(name string) bool { return config.IsTaskHostAllowed(&task, name) }) {
		return nil
	}
	return errors.New(errors.ErrConfig,
		fmt.Sprintf("Task '%s' has no host left to run on (excluded: %s)", taskName, sortedNames(excluded)),
		fmt.Sprintf("This task is restricted to: %s. Drop --exclude-host for one of them.", util.JoinOrNone(task.Hosts)))
}

// printExcludedHosts is the dry-run line for --exclude-host.
func printExcludedHosts(excluded []string) {
	if len(excluded) > 0 {
		fmt.Printf("Excluded hosts: %s\n", sortedNames(excluded))
	}
}

func sortedNames(names []string) string {
	names = slices.Clone(names)
	sort.Strings(names)
	return strings.Join(slices.Compact(names), ", ")
}
