package host

import (
	"context"
	stderrors "errors"
	"fmt"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/logger"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// DefaultPreferenceGrace gives each alias this long to show its host key
// before the next alias is tried.
const DefaultPreferenceGrace = 500 * time.Millisecond

// A login can wait on an agent prompt for minutes. After loginTurn another
// alias may try to log in too, without giving up on the first one.
var loginTurn = 10 * time.Second

// DialFunc calls mayLogIn after verifying the server's host key. If it
// returns an error the dial ends without authenticating.
type DialFunc func(sshAlias string, timeout time.Duration, mayLogIn func() error) (*sshutil.Client, time.Duration, error)

// DialOptions configures DialAliases. The zero value uses sensible defaults.
type DialOptions struct {
	// Context ends the dial, including a wait for a login turn, with an
	// ErrInterrupted error. Defaults to context.Background().
	Context context.Context
	// Timeout is the per-alias dial timeout. Defaults to DefaultProbeTimeout.
	Timeout time.Duration
	// Grace is the head start for each alias. Defaults to DefaultPreferenceGrace.
	Grace time.Duration
	// Slots is how many runs the host takes at once. One with more may be logged
	// in to more often (see logins.WithSlots). Zero counts as one.
	Slots int
	// OnEvent receives EventTrying as each dial starts, EventFailed for
	// observed failures and EventConnected for the winner. Only the calling
	// goroutine sends events, and none arrive after DialAliases returns.
	OnEvent EventHandler
	// Dial overrides the SSH probe for a single alias.
	Dial DialFunc
}

// DialResult describes the winning connection from DialAliases.
type DialResult struct {
	Client  *sshutil.Client
	Alias   string        // The alias that won
	Index   int           // Position of the winning alias in the input list
	Latency time.Duration // Connection latency measured during the dial
}

// DialAliases tries aliases in order. A failure or a missing host key lets
// the next one start. Only one authenticates at a time unless a login stalls.
// The first successful login keeps its connection and cancels the rest.
func DialAliases(hostName string, aliases []string, opts DialOptions) (*DialResult, error) {
	if len(aliases) == 0 {
		return nil, errors.New(errors.ErrConfig,
			fmt.Sprintf("Host '%s' needs at least one SSH connection", hostName),
			"Add something like 'user@hostname' under the 'ssh:' section for this host.")
	}
	if opts.Timeout == 0 {
		opts.Timeout = DefaultProbeTimeout
	}
	if opts.Grace == 0 {
		opts.Grace = DefaultPreferenceGrace
	}

	if opts.Context == nil {
		opts.Context = context.Background()
	}

	ctx, cancel := context.WithCancel(opts.Context)
	defer cancel()
	dials := aliasDials{
		opts: opts, aliases: aliases, race: make(aliasRace, len(aliases)),
		ready: make(chan int), results: make(chan dialOutcome),
		turns: make([]chan struct{}, len(aliases)),
	}
	return dials.run(ctx, hostName)
}

type aliasPhase uint8

const (
	untried aliasPhase = iota
	pacing
	silent
	waiting
	loggingIn
	failed
)

type aliasAttempt struct {
	phase aliasPhase
	until time.Time // end of the head start or the exclusive login turn
}

type aliasRace []aliasAttempt

// next returns the index to start or let log in. With no immediate work
// (-1), wake is when to reconsider, or zero to wait for a dial to report.
func (r aliasRace) next(now time.Time) (index int, wake time.Time) {
	for _, a := range r {
		if a.phase == loggingIn && now.Before(a.until) {
			return -1, a.until
		}
	}
	for i, a := range r {
		switch a.phase {
		case pacing:
			return -1, time.Time{} // another address shouldn't bypass the login wait
		case waiting:
			return i, time.Time{}
		case untried:
			if i > 0 && r[i-1].phase == silent && now.Before(r[i-1].until) {
				return -1, r[i-1].until
			}
			return i, time.Time{}
		}
	}
	return -1, time.Time{}
}

type dialOutcome struct {
	DialResult
	err error
}

// Only run changes the race or sends events. A dial reports on ready when it
// starts connecting and again when it has verified the host key. Only
// then does it wait on its own turn before authenticating.
type aliasDials struct {
	opts    DialOptions
	aliases []string
	race    aliasRace
	ready   chan int
	turns   []chan struct{}
	results chan dialOutcome
}

func (d *aliasDials) run(ctx context.Context, hostName string) (*DialResult, error) {
	failures := make([]error, len(d.aliases))
	for remaining := len(d.aliases); remaining > 0; {
		i, wake := d.race.next(time.Now())
		if i >= 0 {
			d.advance(ctx, i)
			continue
		}
		var timer <-chan time.Time
		if !wake.IsZero() {
			timer = time.After(time.Until(wake))
		}
		select {
		case <-ctx.Done():
			return nil, stopped(ctx, hostName)
		case <-timer:
		case i := <-d.ready:
			if d.race[i].phase == pacing {
				d.race[i] = aliasAttempt{silent, time.Now().Add(d.opts.Grace)}
			} else {
				d.race[i].phase = waiting
			}
		case result := <-d.results:
			if result.err != nil && ctx.Err() != nil {
				return nil, stopped(ctx, hostName) // what the stop broke isn't a failure
			}
			d.emit(result.event())
			if result.err == nil {
				return &result.DialResult, nil
			}
			if stderrors.Is(result.err, sshutil.ErrNoAnswer) {
				return nil, result.err // other aliases usually lead to the same host
			}
			d.race[result.Index].phase = failed
			failures[result.Index] = result.err
			remaining--
		}
	}
	return nil, errors.WrapWithCode(stderrors.Join(failures...), errors.ErrSSH,
		fmt.Sprintf("Couldn't connect to '%s' - tried: %s", hostName, formatFailedAliases(d.aliases)),
		aggregateSuggestion(failures))
}

func stopped(ctx context.Context, hostName string) error {
	return errors.WrapWithCode(ctx.Err(), errors.ErrInterrupted,
		fmt.Sprintf("Stopped connecting to '%s'", hostName),
		"Nothing ran. Run the command again when you want it to run.")
}

func (d *aliasDials) advance(ctx context.Context, i int) {
	if d.race[i].phase == waiting {
		d.race[i] = aliasAttempt{loggingIn, time.Now().Add(loginTurn)}
		close(d.turns[i])
		return
	}

	alias := d.aliases[i]
	d.emit(ConnectionEvent{Type: EventTrying, Alias: alias, Message: fmt.Sprintf("trying alias %s", alias)})
	d.race[i].phase = pacing
	d.turns[i] = make(chan struct{})
	go d.dial(ctx, i, alias, d.turns[i])
}

func (d *aliasDials) dial(ctx context.Context, i int, alias string, turn <-chan struct{}) {
	mayLogIn := func() error {
		select {
		case d.ready <- i:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-turn:
		case <-ctx.Done():
		}
		return ctx.Err()
	}

	starting := func() {
		select {
		case d.ready <- i:
		case <-ctx.Done():
		}
	}
	dial := d.opts.Dial
	if dial == nil {
		dial = func(alias string, timeout time.Duration, mayLogIn func() error) (*sshutil.Client, time.Duration, error) {
			return probeAndConnectWhen(ctx, alias, timeout, d.opts.Slots, false, starting, mayLogIn)
		}
	} else {
		starting()
	}
	client, latency, err := dial(alias, d.opts.Timeout, mayLogIn)
	result := DialResult{Client: client, Alias: alias, Index: i, Latency: latency}
	select {
	case d.results <- dialOutcome{result, err}:
	case <-ctx.Done():
		if client != nil {
			if err := client.Close(); err != nil {
				logger.NewEnvLogger("[host]").Debug("closing late connection to %s: %v", alias, err)
			}
		}
	}
}

func (d *aliasDials) emit(event ConnectionEvent) {
	if d.opts.OnEvent != nil {
		d.opts.OnEvent(event)
	}
}

func (r dialOutcome) event() ConnectionEvent {
	if r.err != nil {
		msg := "connection failed"
		var probeErr *ProbeError
		if stderrors.As(r.err, &probeErr) {
			msg = probeErr.Summary()
		}
		return ConnectionEvent{Type: EventFailed, Alias: r.Alias, Message: msg, Error: r.err}
	}

	msg := fmt.Sprintf("connected via %s", r.Alias)
	if r.Index > 0 {
		msg += " (fallback)"
	}
	return ConnectionEvent{Type: EventConnected, Alias: r.Alias, Message: msg, Latency: r.Latency}
}

// aggregateSuggestion is the advice for a host whose aliases all failed.
// When they failed for the same reason, a dial's own advice is the useful part
// (an untrusted host key, an encrypted key), so the first one's is kept rather
// than replaced by the generic network advice.
func aggregateSuggestion(failures []error) string {
	if sameProbeReason(failures) {
		var structured *errors.Error
		if stderrors.As(failures[0], &structured) && structured.Suggestion != "" {
			return structured.Suggestion
		}
	}
	return "The remote might be offline, or there could be a network/firewall issue."
}

// sameProbeReason reports whether every failure is a probe that failed for the
// same reason.
func sameProbeReason(failures []error) bool {
	var first *ProbeError
	for _, failure := range failures {
		var probeErr *ProbeError
		if !stderrors.As(failure, &probeErr) {
			return len(failures) == 1
		}
		if first == nil {
			first = probeErr
		}
		if probeErr.Reason != first.Reason || probeErr.Via != first.Via {
			return false
		}
	}
	return first != nil
}
