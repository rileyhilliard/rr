package cli

// The wait for the first of several busy hosts: the run stands in line on each
// of them and asks them in turn until it gets one.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/ui"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

const (
	defaultHostWait   = 5 * time.Minute
	hostRetryInterval = 2 * time.Second
)

// hostWait is a run's wait for whichever of several busy hosts it gets first.
type hostWait struct {
	ctx      *WorkflowContext
	lockCfg  config.LockConfig
	command  string
	timeout  time.Duration
	deadline time.Time
	hosts    []hostAttempt  // one that dropped out of the wait has no conn
	tickets  []*lock.Ticket // the run's place in line on each of hosts
	attempts []hostAttempt  // every host the run tried, for its result
	spinner  *ui.Spinner    // nil in structured output
	label    waitLabel      // what the spinner says
	emptying int            // index of the host it counts on to become empty (see countOnOneHost), or noHost
}

// noHost is the index of no host.
const noHost = -1

// roundRobinWait tries the busy hosts in order until one is free or the wait
// ends. Queue joins count towards the wait timeout. holders are the runs that
// have the hosts as the wait starts.
func roundRobinWait(ctx *WorkflowContext, lockedHosts []hostAttempt, lockCfg config.LockConfig, command string, allAttempts []hostAttempt, holders []lockHolderDetail) (*findAvailableHostResult, error) {
	waitStart := time.Now()
	w := &hostWait{
		ctx: ctx, lockCfg: lockCfg, command: command, timeout: lockCfg.WaitTimeout,
		hosts: lockedHosts, attempts: allAttempts, emptying: noHost,
	}
	if w.timeout <= 0 {
		w.timeout = defaultHostWait
	}
	w.deadline = waitStart.Add(w.timeout)
	w.tickets = joinQueues(ctx, lockedHosts, lockCfg, command)
	w.announce(holders)
	var chosen *host.Connection
	defer func() {
		ctx.durations.Queue += time.Since(waitStart)
		finishHostWait(ctx.Context(), lockedHosts, w.tickets, w.spinner, chosen)
	}()

	for {
		if err := w.over(); err != nil {
			return nil, err
		}
		w.countOnOneHost()
		lck, conn, err := w.askEachHost()
		if err != nil {
			return nil, err
		}
		if lck != nil {
			lck.StartHeartbeat()
			chosen = conn
			return &findAvailableHostResult{conn: conn, lock: lck, hostsState: allAttempts}, nil
		}
		w.pause()
	}
}

// over returns the error that ends the wait: the run was stopped, no host is
// left, or the time is up. It's nil while there's something to wait for.
func (w *hostWait) over() error {
	waiting := stillWaitedOn(w.hosts)
	if err := w.ctx.Context().Err(); err != nil {
		return lock.InterruptedError(lockedHostNames(waiting), err)
	}
	if len(waiting) == 0 {
		return waitFailure(w.hosts, w.attempts)
	}
	if time.Until(w.deadline) <= 0 {
		return buildAllHostsLockedError(w.notices(), w.timeout)
	}
	return nil
}

// countOnOneHost keeps a run that needs an empty host from holding up all of
// them: new runs can't pass it on the one it counts on, and may go on sharing
// the others.
func (w *hostWait) countOnOneHost() {
	w.emptying = hostToEmpty(w.hosts, w.emptying)
	for i := range w.hosts {
		if a := &w.hosts[i]; a.conn != nil {
			w.tickets[i].CountOn(i == w.emptying || !needsEmptyHost(a.wait))
		}
	}
}

// hostToEmpty picks the host that the run counts on to become empty: current,
// for as long as the run still waits for that, or else the one with the fewest
// runs, the first of those. It's noHost when the run can share every host.
func hostToEmpty(hosts []hostAttempt, current int) int {
	candidate := func(a *hostAttempt) bool { return a.conn != nil && needsEmptyHost(a.wait) }
	if current != noHost && candidate(&hosts[current]) {
		return current
	}
	best := noHost
	for i := range hosts {
		a := &hosts[i]
		if candidate(a) && (best == noHost || len(holdingsOf(a.wait)) < len(holdingsOf(hosts[best].wait))) {
			best = i
		}
	}
	return best
}

// needsEmptyHost reports whether the run can only have the host when nobody else
// does: it wants all of it, or shares it at another slots value than the runs
// that are there.
func needsEmptyHost(wait lock.Wait) bool {
	return wait.Wants < 2 || wait.Slots > 1 && wait.Slots != wait.Wants
}

// askEachHost tries the hosts in order and returns the lock of the first one the
// run gets, nil when it gets none. An error ends the wait.
func (w *hostWait) askEachHost() (*lock.Lock, *host.Connection, error) {
	for i := range w.hosts {
		if w.ctx.Context().Err() != nil {
			break
		}
		if w.hosts[i].conn == nil {
			continue
		}
		lck, err := w.askHost(i)
		if lck != nil || err != nil {
			return lck, w.hosts[i].conn, err
		}
	}
	return nil, nil, nil
}

// askHost tries to take host i. A host that can't be used drops out of the wait.
func (w *hostWait) askHost(i int) (*lock.Lock, error) {
	a, ctx := &w.hosts[i], w.ctx.Context()
	lck, err := lock.TryAcquire(a.conn, w.lockCfg, w.command,
		w.ctx.lockWarnings(lockStealWarn), lock.WithTicket(w.tickets[i]), lock.WithContext(ctx),
		lock.WithExclusive(w.ctx.exclusive), w.ctx.slowCandidate(a.hostName, w.spinner))
	held := a.noteHolders(err)
	if w.spinner != nil {
		w.showReason()
	}
	if err == nil {
		return lck, nil
	}
	if rrerrors.IsCode(err, rrerrors.ErrInterrupted) && errors.Is(err, sshutil.ErrNoAnswer) {
		return nil, err
	}
	if !held && ctx.Err() == nil {
		a.dropFromWait(ctx, w.tickets[i], err, w.attempts)
	}
	return nil, nil
}

// pause waits until the hosts are due to be asked again, or something ends the
// wait.
func (w *hostWait) pause() {
	if len(stillWaitedOn(w.hosts)) == 0 {
		return
	}
	timer := time.NewTimer(min(hostRetryInterval, time.Until(w.deadline)))
	defer timer.Stop()
	select {
	case <-w.ctx.Context().Done():
	case <-timer.C:
	}
}

// notices says what the run waits for on each host that's still in the wait.
func (w *hostWait) notices() []lockWaitNotice {
	waiting := stillWaitedOn(w.hosts)
	notices := make([]lockWaitNotice, 0, len(waiting))
	for i := range waiting {
		a := &waiting[i]
		notices = append(notices, lockWaitNoticeOn(w.ctx, a.conn, a.wait, w.timeout))
	}
	return notices
}

// joinQueues gives every host a chance to put us in line while the others
// answer. Even several stalled hosts cost only one answer limit.
func joinQueues(ctx *WorkflowContext, hosts []hostAttempt, cfg config.LockConfig, command string) []*lock.Ticket {
	tickets := make([]*lock.Ticket, len(hosts))
	var joins sync.WaitGroup
	for i := range hosts {
		if a := &hosts[i]; a.conn != nil {
			joins.Go(func() {
				tickets[i] = lock.JoinQueue(ctx.Context(), a.conn, cfg, command,
					lock.WithExclusive(ctx.exclusive), lock.WithSlowFunc(ctx.reportSlowOnce(a.hostName)))
			})
		}
	}
	joins.Wait()
	return tickets
}

// announce reports the wait once all hosts have had a chance to queue us. holders
// are the runs that have them.
func (w *hostWait) announce(holders []lockHolderDetail) {
	if !PrettyMode() {
		hostsWaitingEvent(w.notices(), holders, w.timeout)
		return
	}
	w.spinner = ui.NewSpinner("")
	w.showReason()
	w.spinner.Start()
}

// showReason makes the spinner say what the run waits for now.
func (w *hostWait) showReason() {
	notices := w.notices()
	w.label.show(w.spinner, waitMessage(notices, w.timeout), shortWait(notices, w.timeout))
}

// finishHostWait leaves every queue before closing the connections it needs.
// It leaves them at the same time, so hung hosts cost one answer limit.
func finishHostWait(ctx context.Context, hosts []hostAttempt, tickets []*lock.Ticket, spinner *ui.Spinner, chosen *host.Connection) {
	var leaves sync.WaitGroup
	for _, ticket := range tickets {
		leaves.Go(func() { ticket.Leave(ctx) })
	}
	leaves.Wait()
	closeHostsExcept(hosts, chosen)
	if spinner == nil {
		return
	}
	if chosen == nil {
		spinner.Fail()
	} else {
		spinner.Success()
	}
}

// dropFromWait records a host's failure in both the wait and the run's
// history. A dead connection tells us nothing about the host's lock.
func (a *hostAttempt) dropFromWait(ctx context.Context, ticket *lock.Ticket, err error, attempts []hostAttempt) {
	if errors.Is(err, sshutil.ErrNoAnswer) || !a.conn.Alive() {
		a.connErr = err
	} else {
		a.lockErr = err
	}
	a.warnHostSkipped()
	ticket.Leave(ctx)
	a.conn.Close()
	a.conn = nil
	a.record(attempts)
}

// waitFailure prefers a lock failure to a timeout, then a generic disconnect.
func waitFailure(lockedHosts, attempts []hostAttempt) error {
	if err := firstLockErr(lockedHosts); err != nil {
		return err
	}
	if err := firstLockErr(attempts); err != nil {
		return err
	}
	if err := firstNoAnswer(lockedHosts); err != nil {
		return err
	}
	if err := firstNoAnswer(attempts); err != nil {
		return err
	}
	return rrerrors.New(rrerrors.ErrSSH,
		"All host connections lost while waiting",
		"Check network connectivity and try again.")
}

// stillWaitedOn returns the hosts that haven't dropped out of the wait.
func stillWaitedOn(lockedHosts []hostAttempt) []hostAttempt {
	waiting := make([]hostAttempt, 0, len(lockedHosts))
	for i := range lockedHosts {
		if lockedHosts[i].conn != nil {
			waiting = append(waiting, lockedHosts[i])
		}
	}
	return waiting
}

// lockedHostNames lists the hosts a wait is on, for messages.
func lockedHostNames(lockedHosts []hostAttempt) string {
	names := make([]string, 0, len(lockedHosts))
	for i := range lockedHosts {
		names = append(names, lockedHosts[i].hostName)
	}
	return strings.Join(names, ", ")
}
