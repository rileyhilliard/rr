package cli

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
	"maps"
	"os"
	"sort"
	gosync "sync"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/logins"
	"github.com/rileyhilliard/rr/internal/ui"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	"github.com/spf13/cobra"
)

var statusJSON bool

func init() {
	statusCmd.Flags().BoolVar(&statusJSON, "json", false, "output in JSON format")
}

// StatusOutput represents the JSON output for status command.
type StatusOutput struct {
	// Hosts are in preference order: the order a run tries them in.
	Hosts []HostStatus `json:"hosts"`
	// Scope says where Hosts came from: "project" (the .rr.yaml host
	// list), "global" (every host in ~/.rr/config.yaml, alphabetical), or
	// "local" (local mode: this machine only).
	Scope    string          `json:"scope"`
	Selected *Selected       `json:"selected,omitempty"`
	Project  *ProjectMapping `json:"project,omitempty"`
}

// Status scopes: where the listed hosts came from.
const (
	statusScopeProject = "project"
	statusScopeGlobal  = "global"
	// statusScopeLocal: the project is in local mode (local_fallback with
	// no hosts), so runs use this machine and no other host.
	statusScopeLocal = "local"
)

// ProjectMapping answers "where will this tree sync?" per host.
type ProjectMapping struct {
	LocalRoot        string            `json:"local_root,omitempty"`
	Worktree         string            `json:"worktree,omitempty"`
	IsLinkedWorktree bool              `json:"is_linked_worktree"`
	RemoteDirs       map[string]string `json:"remote_dirs"`
	// InPlaceHosts are hosts with local: true. They run in LocalRoot, so
	// they have no entry in RemoteDirs.
	InPlaceHosts []string `json:"in_place_hosts,omitempty"`
}

// buildProjectMapping resolves the current tree's remote directory on each
// listed host, reflecting worktree isolation.
func buildProjectMapping(hosts map[string]config.Host) *ProjectMapping {
	wt := config.DetectWorktree()
	m := &ProjectMapping{
		IsLinkedWorktree: wt.IsLinked,
		Worktree:         wt.Name,
		RemoteDirs:       make(map[string]string, len(hosts)),
	}
	if wt.TopLevel != "" {
		m.LocalRoot = wt.TopLevel
	} else {
		// No repo: the project root (where .rr.yaml is), which is where a
		// sync starts and an in-place host runs, or the current directory.
		m.LocalRoot = config.DefaultLocalHostDir()
	}
	for name := range hosts {
		if hosts[name].Local {
			m.InPlaceHosts = append(m.InPlaceHosts, name)
			continue
		}
		m.RemoteDirs[name] = config.ExpandRemote(hosts[name].Dir)
	}
	sort.Strings(m.InPlaceHosts)
	return m
}

// HostStatus represents a single host's status.
type HostStatus struct {
	Name    string        `json:"name"`
	Aliases []AliasStatus `json:"aliases"`
	Healthy bool          `json:"healthy"`
	Status  string        `json:"status"`
	Error   string        `json:"error,omitempty"`
}

// AliasStatus represents a single SSH alias's probe result.
type AliasStatus struct {
	Alias   string `json:"alias"`
	Status  string `json:"status"` // "connected", "failed"
	Latency string `json:"latency,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Selected is the first free host in preference order, or the first busy
// host when every host that answered is busy.
type Selected struct {
	Host  string `json:"host"`
	Alias string `json:"alias"`
}

// statusCommand implements the status command logic.
func statusCommand() error {
	resolved, err := config.LoadResolved(Config())
	if errors.IsCode(err, errors.ErrConfigNotFound) && Config() == "" {
		// A checkout without .rr.yaml inside one that has it: that config
		// is skipped so a run doesn't use the other checkout's code. Status
		// runs no code, so it shows the global hosts, like rr monitor.
		global, globalErr := config.LoadGlobal()
		if globalErr != nil {
			return globalErr
		}
		resolved = &config.ResolvedConfig{Global: global, Project: config.DefaultConfig(), Source: config.GlobalOnly}
	} else if err != nil {
		return err
	}

	if len(resolved.Global.Hosts) == 0 && !configLocalMode(resolved) {
		return errors.New(errors.ErrConfig,
			"No hosts configured",
			"Add a host with 'rr host add' first.")
	}

	order, hosts, scope, err := statusHosts(resolved)
	if err != nil {
		return err
	}

	if err := checkLooks(logins.Status, order, hosts); err != nil {
		return err
	}
	results := checkStatus(order, hosts, resolved)
	selected := findSelectedHost(results)

	// Where does this tree sync? (reflects worktree isolation)
	mapping := buildProjectMapping(hosts)

	// JSON output: explicit --json flag, or default structured mode (not --pretty)
	if statusJSON || MachineMode() {
		return outputStatusJSON(results, scope, selected, mapping)
	}

	return outputStatusText(results, scope, selected, mapping)
}

// statusHosts returns the hosts a run from here would use, in the order it
// tries them: this machine in local mode, the project's hosts list (or host)
// when .rr.yaml names one, otherwise every global host alphabetically, which
// is also how a run orders them.
func statusHosts(resolved *config.ResolvedConfig) ([]string, map[string]config.Host, string, error) {
	if configLocalMode(resolved) {
		// Runs go to this machine without trying any host: through the
		// global local host when there is one, as resolveExecTarget does.
		name, h := config.LocalHost(resolved)
		if name == "" {
			name, h = host.LocalAlias, config.Host{Local: true}
		}
		return []string{name}, map[string]config.Host{name: h}, statusScopeLocal, nil
	}

	if resolved.Project != nil && (len(resolved.Project.Hosts) > 0 || resolved.Project.Host != "") {
		order, hosts, err := config.ResolveHosts(resolved, "")
		if err != nil {
			return nil, nil, "", err
		}
		return order, hosts, statusScopeProject, nil
	}

	order := make([]string, 0, len(resolved.Global.Hosts))
	for name := range resolved.Global.Hosts {
		order = append(order, name)
	}
	sort.Strings(order)
	return order, resolved.Global.Hosts, statusScopeGlobal, nil
}

// probeResult holds the result of probing a single host.
type probeResult struct {
	HostName string
	Aliases  []host.ProbeResult
	Answer   PsHost
}

// checkStatus asks every host at the same time and returns the results in
// preference order. What connecting says about an alias is its result. Only
// the aliases that weren't needed are probed, so a check costs a host one
// login for each alias.
func checkStatus(order []string, hosts map[string]config.Host, resolved *config.ResolvedConfig) []probeResult {
	timeout := resolved.Global.Defaults.ProbeTimeout
	if timeout <= 0 {
		timeout = host.DefaultProbeTimeout
	}
	results := make([]probeResult, len(order))
	var wg gosync.WaitGroup
	for i, name := range order {
		wg.Go(func() {
			var dialed aliasResults
			answer := askHost(name, hosts[name], resolved.Project.Lock, timeout, dialed.record)
			results[i] = probeResult{HostName: name, Answer: answer, Aliases: dialed.complete(hosts[name], timeout)}
		})
	}
	wg.Wait()
	return results
}

// aliasResults collects what connecting to a host said about its aliases.
// askHost can give up while the dial still runs, hence the lock.
type aliasResults struct {
	mu      gosync.Mutex
	byAlias map[string]host.ProbeResult
}

func (r *aliasResults) record(event host.ConnectionEvent) {
	if event.Type != host.EventConnected && event.Type != host.EventFailed {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byAlias == nil {
		r.byAlias = make(map[string]host.ProbeResult)
	}
	r.byAlias[event.Alias] = host.ProbeResult{
		SSHAlias: event.Alias, Latency: event.Latency, Error: event.Error, Success: event.Type == host.EventConnected,
	}
}

// complete returns a result for each of the host's aliases, in order, and
// probes the ones that have none. After a refusal it doesn't: the others
// usually lead to the same host.
func (r *aliasResults) complete(h config.Host, timeout time.Duration) []host.ProbeResult {
	if h.Local {
		return []host.ProbeResult{{SSHAlias: host.LocalAlias, Success: true}}
	}
	r.mu.Lock()
	known := maps.Clone(r.byAlias)
	r.mu.Unlock()
	results := make([]host.ProbeResult, len(h.SSH))
	var refusal error
	for i, alias := range h.SSH {
		result, ok := known[alias]
		switch {
		case ok:
		case refusal != nil:
			result = host.ProbeResult{SSHAlias: alias, Error: refusal}
		default:
			result = host.ProbeAll([]string{alias}, timeout)[0]
		}
		if stderrors.Is(result.Error, sshutil.ErrNoAnswer) {
			refusal = result.Error
		}
		results[i] = result
	}
	return results
}

// findSelectedHost keeps the first busy host as a fallback while looking
// for a free one. The alias is the first that connected in config order.
func findSelectedHost(results []probeResult) *Selected {
	var busy *Selected
	for i := range results {
		result := &results[i]
		switch result.Answer.Status {
		case psNotAnswering, psUnreachable:
			continue
		}
		for _, alias := range result.Aliases {
			if !alias.Success {
				continue
			}
			selected := &Selected{Host: result.HostName, Alias: alias.SSHAlias}
			if result.Answer.Status != psBusy {
				return selected
			}
			if busy == nil {
				busy = selected
			}
			break
		}
	}
	return busy
}

// outputStatusJSON outputs status in JSON format.
// When MachineMode() is enabled, wraps output in the standard JSON envelope.
func outputStatusJSON(results []probeResult, scope string, selected *Selected, mapping *ProjectMapping) error {
	output := StatusOutput{
		Hosts:    make([]HostStatus, 0, len(results)),
		Scope:    scope,
		Selected: selected,
		Project:  mapping,
	}

	for i := range results {
		result := &results[i]
		hostStatus := HostStatus{
			Name:    result.HostName,
			Aliases: make([]AliasStatus, 0, len(result.Aliases)),
			Healthy: result.Answer.answered(),
			Status:  result.Answer.Status,
		}

		if !hostStatus.Healthy {
			hostStatus.Error = result.Answer.Error
		}
		for _, alias := range result.Aliases {
			as := AliasStatus{
				Alias: alias.SSHAlias,
			}
			if alias.Success {
				as.Status = "connected"
				as.Latency = alias.Latency.String()
			} else {
				as.Status = "failed"
				if alias.Error != nil {
					as.Error = alias.Error.Error()
				}
			}
			hostStatus.Aliases = append(hostStatus.Aliases, as)
		}

		output.Hosts = append(output.Hosts, hostStatus)
	}

	// Use envelope wrapper in machine mode
	if MachineMode() {
		return WriteJSONSuccess(os.Stdout, output)
	}

	// Legacy --json behavior (no envelope)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(output)
}

// statusRow shows each alias's own connection failure. On a connected
// alias the host's answer determines whether a run can use it.
func statusRow(result *probeResult, alias host.ProbeResult) ui.StatusTableRow {
	row := ui.StatusTableRow{Host: result.HostName, Alias: alias.SSHAlias, Status: "fail"}
	switch {
	case !alias.Success:
		row.Latency = "Connection failed"
		if alias.Error != nil {
			row.Latency = shortCause(alias.Error)
		}
	case result.Answer.Status == psNotAnswering:
		row.Latency = connectedNoAnswer
	case result.Answer.Status == psUnreachable:
		row.Latency = shortCause(result.Answer.cause)
	default:
		row.Status = "ok"
		row.Latency = formatLatency(alias.Latency)
		if result.Answer.Status == psBusy {
			row.Latency += " (busy)"
		}
	}
	return row
}

// outputStatusText outputs status in human-readable format using a table.
func outputStatusText(results []probeResult, scope string, selected *Selected, mapping *ProjectMapping) error {
	mutedStyle := lipgloss.NewStyle().Foreground(ui.ColorMuted)
	errorStyle := lipgloss.NewStyle().Foreground(ui.ColorError)

	// Build table rows
	var rows []ui.StatusTableRow
	for i := range results {
		result := &results[i]
		for _, alias := range result.Aliases {
			rows = append(rows, statusRow(result, alias))
		}
	}

	// Convert selected to table selection
	var tableSelection *ui.StatusTableSelection
	if selected != nil {
		tableSelection = &ui.StatusTableSelection{
			Host:  selected.Host,
			Alias: selected.Alias,
		}
	}

	// Render the table
	fmt.Println(ui.RenderStatusTable(rows, tableSelection))

	// Show selected summary
	if selected != nil {
		fmt.Printf("Selected: %s %s\n",
			selected.Host,
			mutedStyle.Render(fmt.Sprintf("(via %s)", selected.Alias)),
		)
	} else {
		fmt.Printf("Selected: %s\n", errorStyle.Render("none (no hosts answered)"))
	}
	switch scope {
	case statusScopeProject:
		fmt.Println(mutedStyle.Render("Hosts from .rr.yaml, in the order runs try them. A run skips a locked host."))
	case statusScopeLocal:
		fmt.Println(mutedStyle.Render("Runs use this machine: local_fallback is on and there are no hosts to try."))
	default:
		fmt.Println(mutedStyle.Render("All hosts in ~/.rr/config.yaml, alphabetically. Set 'hosts:' in .rr.yaml to pick a project's hosts and their order."))
	}

	// Show where this tree syncs (worktree-aware)
	if mapping != nil && (len(mapping.RemoteDirs) > 0 || len(mapping.InPlaceHosts) > 0) {
		fmt.Println()
		treeDesc := "This tree"
		if mapping.IsLinkedWorktree {
			treeDesc = fmt.Sprintf("This worktree (%s)", mapping.Worktree)
		}
		hostNames := make([]string, 0, len(mapping.RemoteDirs))
		for name := range mapping.RemoteDirs {
			hostNames = append(hostNames, name)
		}
		sort.Strings(hostNames)
		for _, name := range mapping.InPlaceHosts {
			fmt.Printf("%s runs in place on %s\n", treeDesc, name)
		}
		for _, name := range hostNames {
			fmt.Printf("%s syncs to: %s\n", treeDesc, mutedStyle.Render(fmt.Sprintf("%s:%s", name, mapping.RemoteDirs[name])))
		}
	}

	return nil
}

// formatLatency formats a duration as a human-readable latency string.
func formatLatency(d time.Duration) string {
	if d < time.Millisecond {
		return "<1ms"
	}
	return fmt.Sprintf("%dms", d.Milliseconds())
}

// Update the statusCmd to use statusCommand
func init() {
	// Override the RunE to use our implementation
	statusCmd.RunE = func(cmd *cobra.Command, args []string) error {
		return statusCommand()
	}
}
