package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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

// hostAttempt tracks the result of trying to connect and lock a host.
type hostAttempt struct {
	hostName   string
	conn       *host.Connection
	connErr    error
	lockErr    error          // Lock failure other than lock.ErrLocked (host connected)
	lockHolder string         // Who holds the lock (if locked)
	lockInfo   *lock.LockInfo // Structured holder info (nil if unreadable)
}

// lockHolderDetail describes a lock holder in the result envelope.
type lockHolderDetail struct {
	Host        string  `json:"host"`
	User        string  `json:"user,omitempty"`
	Pid         int     `json:"pid,omitempty"`
	Command     string  `json:"command,omitempty"`
	AgeS        float64 `json:"age_s,omitempty"`
	SameMachine bool    `json:"same_machine"`
}

// MarshalJSON leaves same_machine out for a holder whose lock info couldn't
// be read: rr doesn't know where it runs, and false would say it does.
func (d lockHolderDetail) MarshalJSON() ([]byte, error) {
	type detail lockHolderDetail // no methods, so no recursion
	if d.Pid != 0 || d.User != "" {
		return json.Marshal(detail(d))
	}
	return json.Marshal(struct {
		detail
		SameMachine *bool `json:"same_machine,omitempty"`
	}{detail: detail(d)})
}

// fallbackDetail explains a local fallback in the result envelope.
type fallbackDetail struct {
	Reason  string             `json:"reason"` // host.LocalReasonHostsUnreachable or host.LocalReasonAllHostsLocked
	WaitedS float64            `json:"waited_s,omitempty"`
	Holders []lockHolderDetail `json:"holders,omitempty"`
}

// findAvailableHostResult contains the result of finding an available host.
// A fallback's conn has LocalReason set and no lock yet.
type findAvailableHostResult struct {
	conn       *host.Connection
	lock       *lock.Lock
	hostsState []hostAttempt // State of all hosts tried
}

// allLockedAction is the decision for the "every host is locked" scenario.
type allLockedAction int

const (
	// actionWaitThenError waits for a lock then errors on timeout (fallback disabled for busy hosts).
	actionWaitThenError allLockedAction = iota
	// actionFallbackImmediately goes local right away (always mode, no local holders).
	actionFallbackImmediately
	// actionWaitThenFallback waits first, then goes local on timeout (always
	// mode with a same-machine holder: the holder is likely the user's own
	// run, so waiting briefly beats silently running locally).
	actionWaitThenFallback
)

// resolveAllLockedAction decides what to do when every host is locked.
func resolveAllLockedAction(mode config.LocalFallbackMode, holders []lockHolderDetail) allLockedAction {
	if mode != config.LocalFallbackAlways {
		return actionWaitThenError
	}
	for _, h := range holders {
		if h.SameMachine {
			return actionWaitThenFallback
		}
	}
	return actionFallbackImmediately
}

// holderDetails converts locked-host attempts into envelope-ready holder info.
func holderDetails(lockedHosts []hostAttempt) []lockHolderDetail {
	details := make([]lockHolderDetail, 0, len(lockedHosts))
	for _, a := range lockedHosts {
		d := lockHolderDetail{Host: a.hostName}
		if a.lockInfo != nil {
			d.User = a.lockInfo.User
			d.Pid = a.lockInfo.PID
			d.Command = a.lockInfo.Command
			d.AgeS = a.lockInfo.Age().Round(time.Second).Seconds()
			d.SameMachine = a.lockInfo.SameMachine()
		}
		details = append(details, d)
	}
	return details
}

// describeHolders renders holder details for human-facing messages.
func describeHolders(holders []lockHolderDetail) string {
	parts := make([]string, 0, len(holders))
	for _, h := range holders {
		desc := h.Host
		if command := lock.ShortCommand(h.Command); command != "" {
			desc += fmt.Sprintf(": '%s'", command)
		}
		if h.Pid != 0 {
			desc += fmt.Sprintf(" (pid %d", h.Pid)
			if h.SameMachine {
				desc += ", this machine"
			}
			desc += ")"
		}
		parts = append(parts, desc)
	}
	return strings.Join(parts, "; ")
}

// lockStealWarn surfaces lock-steal warnings from TryAcquire in the active
// output mode, so steals during load-balanced host selection are as visible
// as those from blocking Acquire.
func lockStealWarn(msg string) {
	if PrettyMode() {
		ui.PrintWarning(msg)
		return
	}
	WritePhaseEvent(PhaseEvent{
		Type:    "phase",
		Phase:   "connect",
		Status:  "warn",
		Details: map[string]interface{}{"message": msg},
	})
}

// warnHostSkipped reports why the run goes on without this host.
func (a hostAttempt) warnHostSkipped() {
	reason := a.connErr
	prefix := "Skipping " + a.hostName
	if a.lockErr != nil {
		reason = a.lockErr
		prefix += ", its lock can't be taken"
	}
	cause := ErrorToJSON(reason)
	msg := fmt.Sprintf("%s: %s. %s", prefix, strings.TrimSuffix(cause.Message, "."), cause.Suggestion)
	if PrettyMode() {
		ui.PrintWarning(msg)
		return
	}
	WritePhaseEvent(PhaseEvent{
		Type:    "phase",
		Phase:   "connect",
		Status:  "warn",
		Host:    a.hostName,
		Details: map[string]interface{}{"message": msg, "error": cause},
	})
}

// emitFallbackWarning makes a local fallback unmissable in both output modes.
// hostName is where the run falls back to: the local host, or "local".
func emitFallbackWarning(fb fallbackDetail, hostName string) {
	if PrettyMode() {
		msg := "Falling back to LOCAL execution - " + host.DescribeLocalReason(fb.Reason)
		if len(fb.Holders) > 0 {
			msg += " (" + describeHolders(fb.Holders) + ")"
		}
		ui.PrintWarning(msg)
		return
	}

	details := map[string]interface{}{
		"local_fallback": true,
		"reason":         fb.Reason,
	}
	if len(fb.Holders) > 0 {
		details["holders"] = fb.Holders
	}
	if fb.WaitedS > 0 {
		details["waited_s"] = fb.WaitedS
	}
	WritePhaseEvent(PhaseEvent{
		Type:    "phase",
		Phase:   "connect",
		Status:  "warn",
		Host:    hostName,
		Details: details,
	})
}

// findAvailableHost tries to find a host that is both connectable and not locked.
// It iterates through hosts in the project's hosts: order when that list is
// set, and in alphabetical order of the global hosts otherwise, trying to
// connect and acquire a non-blocking lock on each.
//
// The function implements load balancing by:
//  1. Trying each host sequentially with non-blocking lock acquisition
//  2. If a host is locked, immediately trying the next host
//  3. If all hosts are locked, following local_fallback: run locally right
//     away, wait (lock.wait_timeout) and then run locally, or round-robin
//     wait and error when fallback is off
//  4. If a host connected but its lock failed for a reason other than being
//     held, returning that lock error
//  5. If no host is reachable and local_fallback is on, running locally
//
// Returns:
//   - result with conn, lock, and state information on success
//   - error if no host is available (after timeout if waiting)
func findAvailableHost(ctx *WorkflowContext, opts WorkflowOptions) (*findAvailableHostResult, error) {
	// Host order is determined by project config (hosts list order) or alphabetical for global hosts
	hostNames := ctx.selector.GetHostNames()
	if opts.TTY {
		var err error
		if hostNames, err = ttyCandidates(hostNames, ctx.Resolved.Global.Hosts); err != nil {
			return nil, err
		}
	}

	if len(hostNames) == 0 {
		return nil, rrerrors.New(rrerrors.ErrConfig,
			"No hosts configured",
			"Add at least one host with 'rr host add'.")
	}

	return tryHosts(ctx, opts, hostNames, ctx.selector.SelectHost)
}

// tryHosts connects to the candidates in order, keeping busy hosts for the wait.
func tryHosts(ctx *WorkflowContext, opts WorkflowOptions, hostNames []string, connect func(string) (*host.Connection, error)) (*findAvailableHostResult, error) {
	// Get lock config from project or use defaults
	lockCfg := config.DefaultConfig().Lock
	if ctx.Resolved.Project != nil {
		lockCfg = ctx.Resolved.Project.Lock
	}

	needsLock := lockCfg.Enabled && !opts.SkipLock
	attempts := make([]hostAttempt, 0, len(hostNames))
	var lockedHosts []hostAttempt
	for _, name := range hostNames {
		if err := ctx.Context().Err(); err != nil {
			closeHostsExcept(lockedHosts, nil)
			return nil, lock.InterruptedError(name, err)
		}
		attempt := hostAttempt{hostName: name}
		var lck *lock.Lock
		attempt.conn, attempt.connErr = connect(name)
		if rrerrors.IsCode(attempt.connErr, rrerrors.ErrInterrupted) {
			closeHostsExcept(lockedHosts, nil)
			return nil, attempt.connErr
		}
		if attempt.connErr == nil && needsLock {
			var err error
			lck, err = attempt.tryLock(ctx, lockCfg, opts.Command)
			if err != nil {
				closeHostsExcept(lockedHosts, nil)
				return nil, err
			}
		}
		attempts = append(attempts, attempt)
		switch {
		case attempt.connErr != nil || attempt.lockErr != nil:
			if len(hostNames) > 1 {
				attempt.warnHostSkipped()
			}
		case needsLock && lck == nil:
			lockedHosts = append(lockedHosts, attempt)
		default:
			closeHostsExcept(lockedHosts, nil)
			lck.StartHeartbeat()
			return &findAvailableHostResult{conn: attempt.conn, lock: lck, hostsState: attempts}, nil
		}
	}
	if err := ctx.Context().Err(); err != nil {
		closeHostsExcept(lockedHosts, nil)
		return nil, lock.InterruptedError(strings.Join(hostNames, ", "), err)
	}
	return afterFirstPass(ctx, opts, lockCfg, lockedHosts, attempts)
}

// tryLock keeps a busy connection open for the wait. Only an interruption
// stops the search. Other failures belong to this host alone.
func (a *hostAttempt) tryLock(ctx *WorkflowContext, cfg config.LockConfig, command string) (*lock.Lock, error) {
	lck, err := lock.TryAcquire(a.conn, cfg, command, lock.WithContext(ctx.Context()), lock.WithExclusive(ctx.exclusive),
		ctx.lockWarnings(lockStealWarn), ctx.slowCandidate(a.hostName, nil))
	if err == nil {
		return lck, nil
	}
	if errors.Is(err, lock.ErrLocked) {
		a.lockInfo = lock.GetLockInfo(a.conn, cfg)
		if a.lockInfo != nil {
			a.lockHolder = a.lockInfo.Describe()
		} else {
			a.lockHolder = lock.GetLockHolder(a.conn, cfg)
		}
		return nil, nil
	}
	a.conn.Close()
	if rrerrors.IsCode(err, rrerrors.ErrInterrupted) {
		return nil, err
	}
	if errors.Is(err, sshutil.ErrNoAnswer) {
		a.connErr = err
	} else {
		a.lockErr = err
	}
	return nil, nil
}

func closeHostsExcept(hosts []hostAttempt, keep *host.Connection) {
	for _, a := range hosts {
		if a.conn != nil && a.conn != keep {
			a.conn.Close()
		}
	}
}

// afterFirstPass decides whether to wait, fall back locally or report a failure.
func afterFirstPass(ctx *WorkflowContext, opts WorkflowOptions, lockCfg config.LockConfig, lockedHosts, attempts []hostAttempt) (*findAvailableHostResult, error) {
	if len(lockedHosts) > 0 {
		mode := localFallbackMode(ctx, opts.TaskName)
		// A busy local host means this machine is already running an rr
		// job. Falling back would queue behind it on that host, so wait for
		// any host instead.
		if mode != config.LocalFallbackNever && machineBusy(ctx, lockCfg) {
			mode = config.LocalFallbackNever
		}
		holders := holderDetails(lockedHosts)

		switch resolveAllLockedAction(mode, holders) {
		case actionFallbackImmediately:
			closeHostsExcept(lockedHosts, nil)
			return fallBackLocally(ctx, fallbackDetail{
				Reason:  host.LocalReasonAllHostsLocked,
				Holders: holders,
			}, attempts), nil

		case actionWaitThenFallback:
			waitStart := time.Now()
			result, err := roundRobinWait(ctx, lockedHosts, lockCfg, opts.Command, attempts, holders)
			if err == nil {
				return result, nil
			}
			// The user stopped the wait: nothing should run, here or anywhere.
			// A lock no host could create isn't a busy pool: it fails the run,
			// as it does before the wait.
			if rrerrors.IsCode(err, rrerrors.ErrInterrupted) || rrerrors.IsCode(err, rrerrors.ErrLockFailed) {
				return nil, err
			}
			// Wait exhausted (or connections lost): fall back, loudly
			waited := time.Since(waitStart)
			return fallBackLocally(ctx, fallbackDetail{
				Reason:  host.LocalReasonAllHostsLocked,
				WaitedS: waited.Round(time.Second).Seconds(),
				Holders: holders,
			}, attempts), nil

		default:
			// Fallback disabled for busy hosts: wait, then error
			return roundRobinWait(ctx, lockedHosts, lockCfg, opts.Command, attempts, holders)
		}
	}

	// A host that answered but couldn't create its lock takes precedence.
	if err := firstLockErr(attempts); err != nil {
		return nil, err
	}

	// Every host either failed to connect or stopped answering.
	if localFallbackMode(ctx, opts.TaskName).Enabled() {
		return fallBackLocally(ctx, fallbackDetail{Reason: host.LocalReasonHostsUnreachable}, attempts), nil
	}
	if err := firstNoAnswer(attempts); err != nil {
		return nil, err
	}
	return nil, buildConnectionError(attempts)
}

// firstNoAnswer preserves the host's own timeout and advice.
func firstNoAnswer(attempts []hostAttempt) error {
	for _, a := range attempts {
		if errors.Is(a.connErr, sshutil.ErrNoAnswer) {
			return a.connErr
		}
	}
	return nil
}

// firstLockErr returns the first lock failure among attempts that wasn't a
// held lock, or nil.
func firstLockErr(attempts []hostAttempt) error {
	for _, a := range attempts {
		if a.lockErr != nil {
			return a.lockErr
		}
	}
	return nil
}

// ttyCandidates drops local: true hosts from a --tty run's candidates when
// another host is left: a local host can't give the command a terminal, so
// picking it would refuse the run while a remote further down is free. With
// only local hosts it refuses the run up front, before probing or waiting
// on a busy host's lock.
func ttyCandidates(names []string, hosts map[string]config.Host) ([]string, error) {
	remote := make([]string, 0, len(names))
	for _, name := range names {
		if !hosts[name].Local {
			remote = append(remote, name)
		}
	}
	if len(remote) == 0 && len(names) > 0 {
		return nil, ttyLocalHostError(names...)
	}
	return remote, nil
}

// machineBusy reports whether the global config's local host, the one a
// fallback would run on, is locked by another live run, whether or not it
// was in the pool this run tried. A lock left by a dead process on this
// machine doesn't count.
func machineBusy(ctx *WorkflowContext, lockCfg config.LockConfig) bool {
	if ctx.Resolved == nil || ctx.Resolved.Global == nil {
		return false
	}
	conn := host.LocalMachineConnection(ctx.Resolved.Global.Hosts)
	return conn != nil && lock.IsHeld(conn, lockCfg)
}

// fallBackLocally reports a local fallback (warning event plus
// details.fallback on the result) and returns the result that runs here:
// on the global config's local host when there is one, bare otherwise. The
// caller takes its lock.
func fallBackLocally(ctx *WorkflowContext, fb fallbackDetail, attempts []hostAttempt) *findAvailableHostResult {
	name, h := config.LocalHost(ctx.Resolved)
	conn := host.LocalRunConnection(name, h, fb.Reason)
	emitFallbackWarning(fb, conn.Name)
	ctx.AddResultDetail("fallback", fb)
	return &findAvailableHostResult{conn: conn, hostsState: attempts}
}

// joinQueues gives every host a chance to put us in line while the others
// answer. Even several stalled hosts cost only one answer limit.
func joinQueues(ctx *WorkflowContext, hosts []hostAttempt, cfg config.LockConfig, command string) []*lock.Ticket {
	tickets := make([]*lock.Ticket, len(hosts))
	var joins sync.WaitGroup
	for i, a := range hosts {
		if a.conn != nil {
			joins.Go(func() {
				tickets[i] = lock.JoinQueue(ctx.Context(), a.conn, cfg, command,
					lock.WithExclusive(ctx.exclusive), lock.WithSlowFunc(ctx.reportSlowOnce(a.hostName)))
			})
		}
	}
	joins.Wait()
	return tickets
}

// startHostWait reports the wait once all hosts have had a chance to queue us.
func startHostWait(holders []lockHolderDetail, waitTimeout time.Duration) *ui.Spinner {
	waitMsg := waitMessage(holders, waitTimeout)
	var spinner *ui.Spinner
	if PrettyMode() {
		spinner = ui.NewSpinner(waitMsg)
		spinner.Start()
	} else {
		WritePhaseEvent(PhaseEvent{
			Type:   "phase",
			Phase:  "connect",
			Status: "waiting",
			Details: map[string]interface{}{
				"message":        waitMsg,
				"holders":        holders,
				"wait_timeout_s": waitTimeout.Seconds(),
			},
		})
	}

	return spinner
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

const (
	defaultHostWait   = 5 * time.Minute
	hostRetryInterval = 2 * time.Second
)

// roundRobinWait tries the busy hosts in order until one is free or the wait
// ends. Queue joins count towards the wait timeout.
func roundRobinWait(ctx *WorkflowContext, lockedHosts []hostAttempt, lockCfg config.LockConfig, command string, allAttempts []hostAttempt, holders []lockHolderDetail) (*findAvailableHostResult, error) {
	waitTimeout := lockCfg.WaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = defaultHostWait
	}
	waitStart := time.Now()
	deadline := waitStart.Add(waitTimeout)
	tickets := joinQueues(ctx, lockedHosts, lockCfg, command)
	spinner := startHostWait(holders, waitTimeout)
	var chosen *host.Connection
	defer func() {
		ctx.durations.Queue += time.Since(waitStart)
		finishHostWait(ctx.Context(), lockedHosts, tickets, spinner, chosen)
	}()

	waitCtx := ctx.Context()
	for {
		waiting := stillWaitedOn(lockedHosts)
		if err := waitCtx.Err(); err != nil {
			return nil, lock.InterruptedError(lockedHostNames(waiting), err)
		}
		if len(waiting) == 0 {
			return nil, waitFailure(lockedHosts, allAttempts)
		}
		if time.Until(deadline) <= 0 {
			return nil, buildAllHostsLockedError(waiting, waitTimeout)
		}

		for i, attempt := range lockedHosts {
			if waitCtx.Err() != nil {
				break
			}
			if attempt.conn == nil {
				continue
			}
			lck, err := lock.TryAcquire(attempt.conn, lockCfg, command,
				ctx.lockWarnings(lockStealWarn), lock.WithTicket(tickets[i]), lock.WithContext(waitCtx),
				lock.WithExclusive(ctx.exclusive),
				ctx.slowCandidate(attempt.hostName, spinner))
			if spinner != nil {
				spinner.SetLabel(waitMessage(holders, waitTimeout))
			}
			if err == nil {
				lck.StartHeartbeat()
				chosen = attempt.conn
				return &findAvailableHostResult{conn: chosen, lock: lck, hostsState: allAttempts}, nil
			}
			if rrerrors.IsCode(err, rrerrors.ErrInterrupted) && errors.Is(err, sshutil.ErrNoAnswer) {
				return nil, err
			}
			if waitCtx.Err() == nil && !errors.Is(err, lock.ErrLocked) {
				lockedHosts[i].dropFromWait(waitCtx, tickets[i], err, allAttempts)
			}
		}

		if len(stillWaitedOn(lockedHosts)) == 0 {
			continue
		}
		timer := time.NewTimer(min(hostRetryInterval, time.Until(deadline)))
		select {
		case <-waitCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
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
	for i := range attempts {
		if attempts[i].hostName == a.hostName {
			attempts[i] = *a
			break
		}
	}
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
	for _, a := range lockedHosts {
		if a.conn != nil {
			waiting = append(waiting, a)
		}
	}
	return waiting
}

// lockedHostNames lists the hosts a wait is on, for messages.
func lockedHostNames(lockedHosts []hostAttempt) string {
	names := make([]string, 0, len(lockedHosts))
	for _, a := range lockedHosts {
		names = append(names, a.hostName)
	}
	return strings.Join(names, ", ")
}

// waitMessage says exactly what the round-robin wait is waiting on.
func waitMessage(holders []lockHolderDetail, timeout time.Duration) string {
	for _, h := range holders {
		if h.SameMachine {
			desc := describeHolders([]lockHolderDetail{h})
			return fmt.Sprintf("All hosts locked by your own runs: %s; waiting up to %s", desc, timeout)
		}
	}
	return fmt.Sprintf("All hosts locked; waiting up to %s", timeout)
}

// buildConnectionError builds an error message for when no hosts could connect.
func buildConnectionError(attempts []hostAttempt) error {
	if len(attempts) == 0 {
		return rrerrors.New(rrerrors.ErrSSH,
			"No hosts configured",
			"Add at least one host to your .rr.yaml file.")
	}

	// Build list of hosts and their errors
	var failedHosts []string
	var failures []error
	for _, a := range attempts {
		if a.connErr != nil {
			failedHosts = append(failedHosts, a.hostName)
			failures = append(failures, a.connErr)
		}
	}

	if len(failures) == 1 {
		// The dial's own error already names the host, its aliases, and
		// what to check.
		return failures[0]
	}

	// Keep each host's failure as the cause, so the error says why each one
	// couldn't be reached.
	return rrerrors.WrapWithCode(errors.Join(failures...), rrerrors.ErrSSH,
		fmt.Sprintf("Couldn't connect to any host (tried: %s)", strings.Join(failedHosts, ", ")),
		"Check if your hosts are reachable and your SSH configuration.")
}

// buildAllHostsLockedError builds an error message for when all hosts are locked.
func buildAllHostsLockedError(lockedHosts []hostAttempt, timeout time.Duration) error {
	holders := make([]string, 0, len(lockedHosts))
	for _, a := range lockedHosts {
		holder := a.lockHolder
		if holder == "" {
			holder = "unknown"
		}
		holders = append(holders, fmt.Sprintf("%s (held by %s)", a.hostName, holder))
	}

	return rrerrors.New(rrerrors.ErrLock,
		fmt.Sprintf("All hosts are locked - timed out after %s", timeout),
		fmt.Sprintf("Locked hosts: %v. Run it again later, or raise lock.wait_timeout to wait longer. 'rr ps' shows who holds each host.", holders))
}

// setupWorkflowLoadBalanced performs workflow setup with load balancing.
// This is an alternative to the original SetupWorkflow that supports
// distributing work across multiple hosts.
//
// The key difference is the phase order:
// 1. Connect + Lock (combined, iterating through hosts)
// 2. Sync (only to the host we got)
//
// This avoids syncing to a host we can't lock.
func setupWorkflowLoadBalanced(ctx *WorkflowContext, opts WorkflowOptions) error {
	start := time.Now()
	defer func() { ctx.durations.Connect = time.Since(start) - ctx.durations.Queue }()

	if !PrettyMode() {
		return setupWorkflowLoadBalancedStructured(ctx, opts)
	}

	connDisplay := ui.NewConnectionDisplay(os.Stdout)
	connDisplay.SetQuiet(opts.Quiet)
	connDisplay.Start()

	ctx.selector.SetEventHandler(func(event host.ConnectionEvent) {
		switch event.Type {
		case host.EventFailed:
			status := mapProbeErrorToStatus(event.Error)
			connDisplay.AddAttempt(event.Alias, status, event.Latency, event.Message)
		case host.EventConnected:
			connDisplay.AddAttempt(event.Alias, ui.StatusSuccess, event.Latency, "")
		}
	})

	result, err := findAvailableHost(ctx, opts)
	if err != nil {
		connDisplay.Fail(err.Error())
		return err
	}

	ctx.Conn = result.conn
	ctx.Lock = result.lock

	if ctx.Conn.LocalReason != "" {
		connDisplay.SuccessLocal(localRunDetail(ctx.Conn))
	} else {
		connDisplay.Success(ctx.Conn.Name, ctx.Conn.Alias)
	}

	return nil
}

func setupWorkflowLoadBalancedStructured(ctx *WorkflowContext, opts WorkflowOptions) error {
	connectStart := time.Now()
	reporter := ctx.GetReporter()
	reporter.PhaseStart("connect")

	result, err := findAvailableHost(ctx, opts)
	if err != nil {
		reporter.PhaseFailed("connect", err)
		return err
	}

	ctx.Conn = result.conn
	ctx.Lock = result.lock

	reporter.PhaseComplete("connect", ctx.Conn.Name, time.Since(connectStart))

	return nil
}
