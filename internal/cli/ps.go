package cli

// The `rr ps` command: asks each host which runs have it and who is waiting for
// it. It only reads.

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"strings"
	gosync "sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/logins"
	"github.com/rileyhilliard/rr/internal/ui"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// PsOptions holds options for the ps command.
type PsOptions struct {
	Host string // only this host; empty for all
}

// PsOutput is the data rr ps reports in structured mode.
type PsOutput struct {
	Hosts []PsHost `json:"hosts"` // in the order the config lists them
}

// PsHost is who has one host, and its queue.
type PsHost struct {
	Name    string         `json:"name"`
	Status  string         `json:"status"`           // free | busy | not_answering | unreachable
	Holder  *PsRun         `json:"holder,omitempty"` // the longest-running one; nil on a busy host whose lock doesn't say who took it
	Holders []PsHolder     `json:"holders"`          // longest-running first; empty like Holder
	Waiting []PsWaitingRun `json:"waiting"`          // next in line first
	Error   string         `json:"error,omitempty"`  // why the host, or only its queue, couldn't be read

	// Both are nil on a host that didn't answer.
	Slots     *int `json:"slots,omitempty"`      // how many the host has now; this machine's setting for it when it's free
	FreeSlots *int `json:"free_slots,omitempty"` // how many a new run from this machine and directory could take now

	configured int // this machine's slots for it. Slots is 1 while one run has all of it
	// cause is the error behind Error. --pretty shortens it to one line.
	cause error
}

// Host statuses in PsHost.
const (
	psFree         = "free"
	psBusy         = "busy"
	psNotAnswering = "not_answering"
	psUnreachable  = "unreachable"
)

const connectedNoAnswer = "connected, but not answering"

// PsRun is a run that holds a host or waits for one. Fields an older rr
// didn't record are left out.
type PsRun struct {
	User        string `json:"user,omitempty"`
	Hostname    string `json:"hostname,omitempty"`
	Command     string `json:"command,omitempty"`
	Dir         string `json:"dir,omitempty"` // the directory it works in on the host
	PID         int    `json:"pid"`
	AgeS        *int64 `json:"age_s,omitempty"` // whole seconds since it took the host, or joined the queue
	SameMachine bool   `json:"same_machine"`    // it was started from this machine
}

// PsHolder is a run that has a host, or some of its slots. One whose info can't
// be read has only its slots, and pid 0.
type PsHolder struct {
	PsRun
	Slots []int `json:"held_slots"` // 0 alone for a run with the whole host
}

// PsWaitingRun is a run in a host's queue.
type PsWaitingRun struct {
	PsRun
	Resuming  bool `json:"resuming"`  // it let others have the host between its tasks and wants it back
	Exclusive bool `json:"exclusive"` // it can only start once the host is empty
}

var psHostFlag string

var psCmd = &cobra.Command{
	Use:     "ps",
	Aliases: []string{"locks"},
	Args:    rejectPsArgs,
	Short:   "Show what is running on each host and who is waiting",
	Long: `Show which runs hold each host, and which are waiting for it in order.

Asks the project's hosts, or every host in ~/.rr/config.yaml outside a
project. It only reads: no lock is released and no waiting run loses its place.

Each host is one of:
  free           nobody holds it (a lock left behind by a dead run counts as free)
  busy           a run holds it; one with slots can still have some free
  not_answering  connected, but commands didn't come back
  unreachable    rr couldn't connect

On a host with slots, holders[] has every run with the slots it has, and
free_slots says how many a new run from this directory could take now.

Exits 0 when at least one host answered, and 1 when none did.

Examples:
  rr ps                   JSON: data.hosts[] with status, holders, slots, free_slots and waiting
  rr ps --pretty          One line per host, with the runs that share it and wait for it below
  rr ps --host gpu-box    One host, even if the project doesn't use it`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return psCommand(PsOptions{Host: psHostFlag})
	},
}

func init() {
	psCmd.Flags().StringVar(&psHostFlag, "host", "", "show a single host (default: all project hosts)")
	rootCmd.AddCommand(psCmd)
}

// rejectPsArgs refuses positional arguments. cobra.NoArgs would call them an
// unknown command, which rr then reports as a missing task. The likely
// mistake is a host name without --host.
func rejectPsArgs(_ *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return errors.New(errors.ErrConfig,
		fmt.Sprintf("rr ps takes no arguments, got '%s'", strings.Join(args, " ")),
		fmt.Sprintf("To see one host, use: rr ps --host %s", args[0]))
}

// psCommand reports each host's holder and queue. It returns ErrHostNotFound
// for an unknown opts.Host, ErrConfig when no hosts are configured, and
// ErrSSH, after printing the report, when no host answered.
func psCommand(opts PsOptions) error {
	resolved, err := loadPsConfig()
	if err != nil {
		return err
	}
	// A host that runs are refused on isn't free.
	if err := config.ValidateGlobal(resolved.Global); err != nil {
		return err
	}
	order, hosts, err := psHosts(resolved, opts.Host)
	if err != nil {
		return err
	}

	if err := checkLooks(logins.Ps, order, hosts); err != nil {
		return err
	}
	answers := askHosts(order, hosts, resolved.Project.Lock, resolved.Global.Defaults.ProbeTimeout)
	failure := noHostAnsweredError(answers)
	if MachineMode() {
		return writeHostReport(os.Stdout, PsOutput{Hosts: answers}, failure)
	}
	if err := writePsReport(os.Stdout, answers); err != nil {
		return err
	}
	return failure
}

// writePsReport keeps a stalled read distinct from a busy host with an
// unreadable queue.
func writePsReport(w io.Writer, answers []PsHost) error {
	for i := range answers {
		var err error
		if answers[i].Status == psNotAnswering {
			icon := colorize(ui.SymbolUnreachable, ui.ColorError)
			_, err = fmt.Fprintf(w, "%s %s: %s\n", icon, answers[i].Name, connectedNoAnswer)
		} else {
			err = writePsText(w, answers[i:i+1])
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// loadPsConfig loads the config, treating a checkout without .rr.yaml inside
// one that has it as no project, like rr status and rr monitor.
func loadPsConfig() (*config.ResolvedConfig, error) {
	resolved, err := config.LoadResolved(Config())
	if err == nil {
		return resolved, nil
	}
	if !errors.IsCode(err, errors.ErrConfigNotFound) || Config() != "" {
		return nil, err
	}
	global, err := config.LoadGlobal()
	if err != nil {
		return nil, err
	}
	return &config.ResolvedConfig{Global: global, Project: config.DefaultConfig(), Source: config.GlobalOnly}, nil
}

// psHosts returns the hosts to ask, in order: only the one named, from all
// configured hosts, or else the ones rr status lists.
func psHosts(resolved *config.ResolvedConfig, only string) ([]string, map[string]config.Host, error) {
	if len(resolved.Global.Hosts) == 0 && !configLocalMode(resolved) {
		return nil, nil, errors.New(errors.ErrConfig,
			"No hosts configured",
			"Add a host with 'rr host add' first.")
	}
	if only != "" {
		return config.ResolveHosts(resolved, only)
	}
	order, hosts, _, err := statusHosts(resolved)
	return order, hosts, err
}

// askHosts asks every host at the same time and returns the answers in order.
func askHosts(order []string, hosts map[string]config.Host, lockCfg config.LockConfig, probeTimeout time.Duration) []PsHost {
	answers := make([]PsHost, len(order))
	var wg gosync.WaitGroup
	for i, name := range order {
		wg.Add(1)
		go func(i int, name string, hostCfg config.Host) {
			defer wg.Done()
			answers[i] = askHost(name, hostCfg, lockCfg, probeTimeout, nil)
		}(i, name, hosts[name])
	}
	wg.Wait()
	return answers
}

// psReadTimeout is how long a host gets, on top of the probe timeout, to
// answer what rr ps asks. It's a handful of short commands, so a host that
// needs longer is hung. A var so tests can shorten it.
var psReadTimeout = 10 * time.Second

// askHost bounds the whole exchange. A timeout before login means the host
// is unreachable. After login it means the host stopped answering commands.
// onDial, if set, hears how each alias it tries does, also after a timeout.
func askHost(name string, hostCfg config.Host, lockCfg config.LockConfig, probeTimeout time.Duration, onDial host.EventHandler) PsHost {
	if probeTimeout <= 0 {
		probeTimeout = host.DefaultProbeTimeout
	}
	limit := probeTimeout + psReadTimeout
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	connected := make(chan struct{})
	answer := make(chan PsHost, 1)
	go func() {
		selector := host.NewSelector(map[string]config.Host{name: hostCfg})
		selector.SetTimeout(probeTimeout)
		selector.SetContext(ctx)
		selector.SetEventHandler(onDial)
		conn, err := selector.SelectHost(name)
		if err != nil {
			answer <- unreachableHost(name, err)
			return
		}
		// This connection belongs to this question alone. Release it even
		// if the overall deadline comes before the lock command's limit.
		context.AfterFunc(ctx, func() { _ = conn.Close() })
		close(connected)
		if ctx.Err() == nil {
			answer <- readHost(conn, lockCfg)
		}
	}()

	select {
	case a := <-answer:
		return a
	case <-time.After(limit):
	}

	select {
	case <-connected:
		return unreachableHost(name, errors.WrapWithCode(sshutil.ErrNoAnswer, errors.ErrSSH,
			fmt.Sprintf("'%s' didn't answer within %s", name, limit),
			"SSH connected, but commands didn't come back. Use another host until it recovers."))
	default:
		return unreachableHost(name, errors.WrapWithCode(context.DeadlineExceeded, errors.ErrSSH,
			fmt.Sprintf("Couldn't connect to '%s' within %s", name, limit),
			"Check the host's SSH settings with 'rr doctor'."))
	}
}

// readHost reads the lock and the queue on a connected host.
func readHost(conn *host.Connection, lockCfg config.LockConfig) PsHost {
	usage, err := lock.ReadUsage(conn, lockCfg)
	var answer PsHost
	switch {
	case usage != nil:
		answer = describeHost(conn, usage, time.Now())
	case errors.IsCode(err, errors.ErrLockFailed):
		answer = unreadableHost(conn)
	default:
		return unreachableHost(conn.Name, err)
	}
	if err != nil {
		answer.Error, answer.cause = strings.TrimSpace(err.Error()), err
	}
	return answer
}

// unreadableHost is the answer for a host that answers but whose lock can't be
// read. No run can take it then, so it isn't free.
func unreadableHost(conn *host.Connection) PsHost {
	slots, free := conn.Host.SlotCount(), 0
	return PsHost{
		Name: conn.Name, Status: psBusy, Slots: &slots, FreeSlots: &free,
		Holders: []PsHolder{}, Waiting: []PsWaitingRun{},
	}
}

// unreachableHost is the answer for a host that couldn't be asked.
func unreachableHost(name string, cause error) PsHost {
	status := psUnreachable
	if stderrors.Is(cause, sshutil.ErrNoAnswer) {
		status = psNotAnswering
	}
	return PsHost{
		Name:    name,
		Status:  status,
		Holders: []PsHolder{},
		Waiting: []PsWaitingRun{},
		Error:   strings.TrimSpace(cause.Error()),
		cause:   cause,
	}
}

// describeHost turns what was read from a host into its answer.
func describeHost(conn *host.Connection, usage *lock.Usage, now time.Time) PsHost {
	slots, free := conn.Host.SlotCount(), usage.FreeSlots(conn)
	if usage.Held {
		slots = usage.Slots
	}
	answer := PsHost{
		Name: conn.Name, Status: psFree, Slots: &slots, FreeSlots: &free,
		Holders: make([]PsHolder, 0, len(usage.Holders)),
		Waiting: make([]PsWaitingRun, 0, len(usage.Waiting)),

		configured: conn.Host.SlotCount(),
	}
	if usage.Held {
		answer.Status = psBusy
	}
	for _, h := range usage.Holders {
		answer.Holders = append(answer.Holders, PsHolder{PsRun: describeHolder(h.Info, now), Slots: h.SlotNumbers()})
	}
	if usage.Longest() != nil {
		answer.Holder = &answer.Holders[0].PsRun // the ones that can't be read come last
	}
	for i := range usage.Waiting {
		answer.Waiting = append(answer.Waiting, PsWaitingRun{
			PsRun:     describeWaiting(&usage.Waiting[i], now),
			Resuming:  usage.Waiting[i].Resuming,
			Exclusive: usage.NeedsEmptyHost(&usage.Waiting[i]),
		})
	}
	return answer
}

// describeHolder is a run that has the host. info is nil when it can't be read.
func describeHolder(info *lock.LockInfo, now time.Time) PsRun {
	if info == nil {
		return PsRun{}
	}
	return PsRun{
		User: info.User, Hostname: info.Hostname, Command: info.Command, Dir: info.Dir,
		PID: info.PID, AgeS: secondsSince(info.Started, now), SameMachine: info.SameMachine(),
	}
}

// describeWaiting is a run in line.
func describeWaiting(run *lock.QueuedRun, now time.Time) PsRun {
	return PsRun{
		User: run.User, Hostname: run.Hostname, Command: run.Command, Dir: run.Dir,
		PID: run.PID, AgeS: secondsSince(run.Since, now), SameMachine: run.SameMachine(),
	}
}

// secondsSince returns the whole seconds from start to now, or nil when start
// wasn't recorded. start comes from another machine's clock, which can be
// ahead of this one, so it's never negative.
func secondsSince(start, now time.Time) *int64 {
	if start.IsZero() {
		return nil
	}
	seconds := max(int64(now.Sub(start)/time.Second), 0)
	return &seconds
}

// answered reports whether the host returned a lock state.
func (h *PsHost) answered() bool {
	return h.Status == psFree || h.Status == psBusy
}

// noHostAnsweredError reports a failure only if no host returned a lock state.
func noHostAnsweredError(answers []PsHost) error {
	var causes []error
	for i := range answers {
		if answers[i].answered() {
			return nil
		}
		causes = append(causes, answers[i].cause)
	}
	return hostReportError(causes)
}
