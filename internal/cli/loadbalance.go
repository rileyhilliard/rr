package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/lock"
	"github.com/rileyhilliard/rr/internal/ui"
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
		if h.Command != "" {
			desc += fmt.Sprintf(": '%s'", h.Command)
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

// warnHostSkipped says on stderr that the run goes on without hostName,
// because its lock failed for a reason other than being held.
func warnHostSkipped(hostName string, err error) {
	cause := ErrorToJSON(err)
	msg := fmt.Sprintf("Skipping %s, its lock can't be taken: %s. %s",
		hostName, strings.TrimSuffix(cause.Message, "."), cause.Suggestion)
	if PrettyMode() {
		ui.PrintWarning(msg)
		return
	}
	WritePhaseEvent(PhaseEvent{
		Type:    "phase",
		Phase:   "connect",
		Status:  "warn",
		Host:    hostName,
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

	// Get lock config from project or use defaults
	lockCfg := config.DefaultConfig().Lock
	if ctx.Resolved.Project != nil {
		lockCfg = ctx.Resolved.Project.Lock
	}

	// Track state for each host
	attempts := make([]hostAttempt, 0, len(hostNames))
	var lockedHosts []hostAttempt

	// Phase 1: Try each host with non-blocking lock
	for _, hostName := range hostNames {
		attempt := hostAttempt{hostName: hostName}

		// Try to connect
		conn, err := ctx.selector.SelectHost(hostName)
		if err != nil {
			attempt.connErr = err
			attempts = append(attempts, attempt)
			continue
		}
		attempt.conn = conn

		// Skip lock if disabled
		if !lockCfg.Enabled || opts.SkipLock {
			return &findAvailableHostResult{
				conn:       conn,
				lock:       nil,
				hostsState: append(attempts, attempt),
			}, nil
		}

		// Try non-blocking lock acquisition
		lck, err := lock.TryAcquire(conn, lockCfg, opts.Command,
			lock.WithWarnFunc(lockStealWarn), lock.WithContext(ctx.Context()))
		if err == nil {
			// Got the lock
			lck.StartHeartbeat()
			return &findAvailableHostResult{
				conn:       conn,
				lock:       lck,
				hostsState: append(attempts, attempt),
			}, nil
		}

		if errors.Is(err, lock.ErrLocked) {
			// Host is locked, record who holds it and try next
			attempt.lockInfo = lock.GetLockInfo(conn, lockCfg)
			if attempt.lockInfo != nil {
				attempt.lockHolder = attempt.lockInfo.Describe()
			} else {
				attempt.lockHolder = lock.GetLockHolder(conn, lockCfg)
			}
			lockedHosts = append(lockedHosts, attempt)
			attempts = append(attempts, attempt)
			// Keep connection open for potential round-robin
			continue
		}

		// The user stopped the run while this host's lock was failing.
		if rrerrors.IsCode(err, rrerrors.ErrInterrupted) {
			conn.Close()
			for _, a := range lockedHosts {
				a.conn.Close()
			}
			return nil, err
		}

		// Other lock error (permission denied on lock.dir, SSH failure
		// mid-acquire, etc.). The host connected, so this is not
		// unreachability; it's reported below if no host works out. A lone
		// host isn't skipped for another, so its error is the only report.
		if len(hostNames) > 1 {
			warnHostSkipped(hostName, err)
		}
		conn.Close()
		attempt.lockErr = err
		attempts = append(attempts, attempt)
	}

	// Phase 2: All hosts tried - handle "all locked" scenario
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
			for _, a := range lockedHosts {
				if a.conn != nil {
					a.conn.Close()
				}
			}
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

	// A host connected but its lock failed: return that error, as the
	// single-host path does, rather than calling the hosts unreachable.
	if err := firstLockErr(attempts); err != nil {
		return nil, err
	}

	// No hosts could be connected to at all. Both non-never local_fallback
	// modes run locally in that case, same as the single-host path.
	if localFallbackMode(ctx, opts.TaskName).Enabled() {
		return fallBackLocally(ctx, fallbackDetail{Reason: host.LocalReasonHostsUnreachable}, attempts), nil
	}
	return nil, buildConnectionError(attempts)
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

// roundRobinWait cycles through locked hosts until one becomes available or
// timeout. A host whose lock fails for another reason than being held drops
// out with a warning; with none left, it returns the lock error a host gave,
// or ErrSSH if every connection was lost. It stops with an ErrInterrupted
// error when the workflow's context is cancelled (Ctrl+C, SIGTERM).
func roundRobinWait(ctx *WorkflowContext, lockedHosts []hostAttempt, lockCfg config.LockConfig, command string, allAttempts []hostAttempt, holders []lockHolderDetail) (*findAvailableHostResult, error) {
	waitTimeout := lockCfg.WaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = 5 * time.Minute // Default
	}

	// Join each host's queue, and leave them all once this run has a host or
	// gives up. Leaving a host needs its connection, so it comes before Close.
	tickets := make([]*lock.Ticket, len(lockedHosts))
	for i, a := range lockedHosts {
		if a.conn != nil {
			tickets[i] = lock.JoinQueue(ctx.Context(), a.conn, lockCfg, command)
		}
	}
	leaveQueues := func() {
		for _, t := range tickets {
			t.Leave()
		}
	}

	waitMsg := waitMessage(holders, waitTimeout)
	startTime := time.Now()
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

	stop := func() {
		if spinner != nil {
			spinner.Fail()
		}
		leaveQueues()
		for _, a := range lockedHosts {
			if a.conn != nil {
				a.conn.Close()
			}
		}
	}
	waitCtx := ctx.Context()

	for {
		if err := waitCtx.Err(); err != nil {
			stop()
			return nil, lock.InterruptedError(lockedHostNames(stillWaitedOn(lockedHosts)), err)
		}
		elapsed := time.Since(startTime)
		if elapsed >= waitTimeout {
			stop()
			return nil, buildAllHostsLockedError(stillWaitedOn(lockedHosts), waitTimeout)
		}

		for i, attempt := range lockedHosts {
			if attempt.conn == nil {
				continue
			}

			lck, err := lock.TryAcquire(attempt.conn, lockCfg, command,
				lock.WithWarnFunc(lockStealWarn), lock.WithTicket(tickets[i]), lock.WithContext(waitCtx))
			if err == nil {
				lck.StartHeartbeat()
				leaveQueues()
				if spinner != nil {
					spinner.Success()
				}
				for j, a := range lockedHosts {
					if j != i && a.conn != nil {
						a.conn.Close()
					}
				}
				return &findAvailableHostResult{
					conn:       attempt.conn,
					lock:       lck,
					hostsState: allAttempts,
				}, nil
			}

			if waitCtx.Err() != nil {
				break // the user stopped the run, so this host's error doesn't matter
			}
			if !errors.Is(err, lock.ErrLocked) {
				warnHostSkipped(attempt.hostName, err)
				tickets[i].Leave()
				// On a dead connection every lock command fails, which says
				// nothing about the host's lock.
				if attempt.conn.Alive() {
					lockedHosts[i].lockErr = err
				}
				attempt.conn.Close()
				lockedHosts[i].conn = nil
			}
		}

		if len(stillWaitedOn(lockedHosts)) == 0 {
			if spinner != nil {
				spinner.Fail()
			}
			if err := waitCtx.Err(); err != nil {
				return nil, lock.InterruptedError(lockedHostNames(lockedHosts), err)
			}
			if err := firstLockErr(lockedHosts); err != nil {
				return nil, err
			}
			if err := firstLockErr(allAttempts); err != nil {
				return nil, err
			}
			return nil, rrerrors.New(rrerrors.ErrSSH,
				"All host connections lost while waiting",
				"Check network connectivity and try again.")
		}

		timer := time.NewTimer(2 * time.Second)
		select {
		case <-waitCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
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
			desc := fmt.Sprintf("pid %d", h.Pid)
			if h.Command != "" {
				desc = fmt.Sprintf("pid %d: %s", h.Pid, h.Command)
			}
			return fmt.Sprintf("All hosts locked by your own runs (%s); waiting up to %s", desc, timeout)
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
