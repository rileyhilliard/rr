package cli

// The `rr ps` command: asks each host who holds its lock and who is waiting
// for it. It only reads.

import (
	"fmt"
	"os"
	"strings"
	gosync "sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
)

// PsOptions holds options for the ps command.
type PsOptions struct {
	Host string // only this host; empty for all
}

// PsOutput is the data rr ps reports in structured mode.
type PsOutput struct {
	Hosts []PsHost `json:"hosts"` // in the order the config lists them
}

// PsHost is one host's holder and queue.
type PsHost struct {
	Name    string         `json:"name"`
	Status  string         `json:"status"`           // free | busy | unreachable
	Holder  *PsRun         `json:"holder,omitempty"` // nil on a busy host whose lock doesn't say who took it
	Waiting []PsWaitingRun `json:"waiting"`          // next in line first
	Error   string         `json:"error,omitempty"`  // why the host, or only its queue, couldn't be read

	// cause is the error behind Error. --pretty shortens it to one line.
	cause error
}

// Host statuses in PsHost.
const (
	psFree        = "free"
	psBusy        = "busy"
	psUnreachable = "unreachable"
)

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

// PsWaitingRun is a run in a host's queue.
type PsWaitingRun struct {
	PsRun
	Resuming bool `json:"resuming"` // it let others have the host between its tasks and wants it back
}

var psHostFlag string

var psCmd = &cobra.Command{
	Use:     "ps",
	Aliases: []string{"locks"},
	Args:    rejectPsArgs,
	Short:   "Show what is running on each host and who is waiting",
	Long: `Show which run holds each host, and which runs are waiting for it in order.

Asks the project's hosts, or every host in ~/.rr/config.yaml outside a
project. It only reads: no lock is released and no waiting run loses its place.

Each host is one of:
  free         nobody holds it (a lock left behind by a dead run counts as free)
  busy         a run holds it
  unreachable  rr couldn't connect, or the host never answered

Exits 0 when at least one host answered, and 1 when none did.

Examples:
  rr ps                   JSON: data.hosts[] with status, holder and waiting
  rr ps --pretty          One line per host, waiting runs below it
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
	order, hosts, err := psHosts(resolved, opts.Host)
	if err != nil {
		return err
	}

	answers := askHosts(order, hosts, resolved.Project.Lock, probeTimeoutOr(0, resolved))
	if PrettyMode() {
		err = writePsText(os.Stdout, answers)
	} else {
		err = WriteJSONSuccess(os.Stdout, PsOutput{Hosts: answers})
	}
	if err != nil {
		return err
	}
	return noHostAnsweredError(answers)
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
			answers[i] = askHost(name, hostCfg, lockCfg, probeTimeout)
		}(i, name, hosts[name])
	}
	wg.Wait()
	return answers
}

// psReadTimeout is how long a host gets, on top of the probe timeout, to
// answer what rr ps asks. It's a handful of short commands, so a host that
// needs longer is hung. A var so tests can shorten it.
var psReadTimeout = 10 * time.Second

// askHost asks one host, and calls it unreachable if it takes too long. The
// limit is around everything because neither step ends by itself: the probe
// timeout only covers the TCP connection, not a server that then stays silent,
// and the lock package's reads have no limit.
func askHost(name string, hostCfg config.Host, lockCfg config.LockConfig, probeTimeout time.Duration) PsHost {
	if probeTimeout <= 0 {
		probeTimeout = host.DefaultProbeTimeout
	}
	limit := probeTimeout + psReadTimeout

	// Buffered, so a late answer doesn't keep the goroutine around.
	answer := make(chan PsHost, 1)
	go func() { answer <- connectAndRead(name, hostCfg, lockCfg, probeTimeout) }()
	select {
	case a := <-answer:
		return a
	case <-time.After(limit):
		return unreachableHost(name, errors.New(errors.ErrSSH,
			fmt.Sprintf("'%s' didn't answer within %s", name, limit),
			"It may be hung or overloaded. Try connecting to it with ssh."))
	}
}

// connectAndRead connects to one host and reads its lock and queue.
func connectAndRead(name string, hostCfg config.Host, lockCfg config.LockConfig, probeTimeout time.Duration) PsHost {
	selector := host.NewSelector(map[string]config.Host{name: hostCfg})
	selector.SetTimeout(probeTimeout)
	conn, err := selector.SelectHost(name)
	if err != nil {
		return unreachableHost(name, err)
	}
	defer conn.Close()
	return readHost(conn, lockCfg)
}

// readHost reads the lock and the queue on a connected host.
func readHost(conn *host.Connection, lockCfg config.LockConfig) PsHost {
	held := lock.IsHeld(conn, lockCfg)
	var holder *lock.LockInfo
	if held {
		holder = lock.GetLockInfo(conn, lockCfg)
	}
	queue, err := lock.ListQueue(conn, lockCfg)
	// IsHeld also says false when it couldn't ask, so "free" only stands if
	// the connection still worked for the read after it.
	if !held && errors.IsCode(err, errors.ErrSSH) {
		return unreachableHost(conn.Name, err)
	}

	answer := describeHost(conn.Name, held, holder, queue, time.Now())
	if err != nil {
		answer.Error, answer.cause = strings.TrimSpace(err.Error()), err
	}
	return answer
}

// unreachableHost is the answer for a host that couldn't be asked.
func unreachableHost(name string, cause error) PsHost {
	return PsHost{
		Name:    name,
		Status:  psUnreachable,
		Waiting: []PsWaitingRun{},
		Error:   strings.TrimSpace(cause.Error()),
		cause:   cause,
	}
}

// describeHost turns what was read from a host into its answer. holder is nil
// when the host is free or its lock can't be read.
func describeHost(name string, held bool, holder *lock.LockInfo, queue []lock.QueuedRun, now time.Time) PsHost {
	answer := PsHost{Name: name, Status: psFree, Waiting: make([]PsWaitingRun, 0, len(queue))}
	if held {
		answer.Status = psBusy
	}
	if holder != nil {
		answer.Holder = &PsRun{
			User: holder.User, Hostname: holder.Hostname, Command: holder.Command, Dir: holder.Dir,
			PID: holder.PID, AgeS: secondsSince(holder.Started, now), SameMachine: holder.SameMachine(),
		}
	}
	for i := range queue {
		run := &queue[i]
		// A ticket has no machine token, so this compares user and hostname.
		owner := lock.LockInfo{User: run.User, Hostname: run.Hostname}
		answer.Waiting = append(answer.Waiting, PsWaitingRun{
			PsRun: PsRun{
				User: run.User, Hostname: run.Hostname, Command: run.Command, Dir: run.Dir,
				PID: run.PID, AgeS: secondsSince(run.Since, now), SameMachine: owner.SameMachine(),
			},
			Resuming: run.Resuming,
		})
	}
	return answer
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

// noHostAnsweredError returns an ErrSSH error when every host is unreachable.
func noHostAnsweredError(answers []PsHost) error {
	for i := range answers {
		if answers[i].Status != psUnreachable {
			return nil
		}
	}
	return errors.New(errors.ErrSSH,
		"Couldn't reach any host",
		"Run 'rr status' to see which SSH aliases are failing, or 'rr doctor' for a full diagnosis.")
}
