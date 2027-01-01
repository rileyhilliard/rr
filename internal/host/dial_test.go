package host

import (
	"context"
	stderrors "errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// dialWinner bounds the whole fallback, including an alias stuck waiting
// for permission to log in. Close the winner before its server shuts down.
func dialWinner(t *testing.T, aliases []string, opts DialOptions) *DialResult {
	t.Helper()
	var win *DialResult
	var err error
	within(t, 5*time.Second, func() { win, err = DialAliases(t.Name(), aliases, opts) })
	require.NoError(t, err)
	t.Cleanup(func() { win.Client.Close() })
	return win
}

func TestRaceAliases_FirstAliasWinsImmediately(t *testing.T) {
	withSSHHome(t)
	lan := startAliasServer(t, nil, nil)
	vpn := startAliasServer(t, nil, nil)
	var events []ConnectionEvent
	win := dialWinner(t, []string{lan.addr, vpn.addr}, DialOptions{
		OnEvent: func(e ConnectionEvent) { events = append(events, e) },
	})

	assert.Equal(t, lan.addr, win.Alias)
	assert.Zero(t, win.Index)
	assert.Positive(t, win.Latency)
	assert.EqualValues(t, 1, lan.connections.Load())
	assert.EqualValues(t, 1, lan.logins.Load())
	assert.Zero(t, vpn.connections.Load(), "a healthy LAN address needs no fallback connection")
	assert.Zero(t, vpn.logins.Load())
	assert.Equal(t, []ConnectionEvent{
		{Type: EventTrying, Alias: lan.addr, Message: "trying alias " + lan.addr},
		{Type: EventConnected, Alias: lan.addr, Message: "connected via " + lan.addr, Latency: win.Latency},
	}, events)
}

func TestRaceAliases_FirstAliasWinsWithinGrace(t *testing.T) {
	withSSHHome(t)
	const grace = 100 * time.Millisecond
	lan := startAliasServer(t, nil, func() error {
		// An agent approval takes longer than the head start.
		<-time.After(2 * grace)
		return nil
	})
	vpn := startAliasServer(t, nil, nil)

	win := dialWinner(t, []string{lan.addr, vpn.addr}, DialOptions{Grace: grace})
	assert.Equal(t, lan.addr, win.Alias)
	assert.EqualValues(t, 1, lan.logins.Load())
	assert.Zero(t, vpn.connections.Load())
	assert.Zero(t, vpn.logins.Load())
}

func refusedAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, ln.Close())
	return ln.Addr().String()
}

func TestRaceAliases_RefusalSkipsGrace(t *testing.T) {
	withSSHHome(t)
	vpn := startAliasServer(t, nil, nil)
	refused := refusedAddress(t)
	var events []ConnectionEvent

	win := dialWinner(t, []string{refused, vpn.addr}, DialOptions{
		Grace:   time.Minute,
		OnEvent: func(e ConnectionEvent) { events = append(events, e) },
	})

	assert.Equal(t, vpn.addr, win.Alias)
	assert.EqualValues(t, 1, vpn.logins.Load())
	require.Len(t, events, 4)
	assert.Equal(t, EventFailed, events[1].Type)
	assert.Equal(t, "connection refused", events[1].Message)
	assert.Equal(t, EventTrying, events[2].Type)
	assert.Equal(t, vpn.addr, events[2].Alias)
}

func TestRaceAliases_LaterAliasWinsAfterGraceExpiry(t *testing.T) {
	for _, route := range []string{"TCP", "ProxyJump"} {
		t.Run(route, func(t *testing.T) {
			withSSHHome(t)
			closed := make(chan struct{})
			first := listen(t, func(c net.Conn) {
				_, _ = io.Copy(io.Discard, c)
				close(closed)
			})
			if route == "ProxyJump" {
				// The system ssh connects to the silent listener. rr sees only
				// the proxy's pipes, and must close them when the fallback wins.
				config := "Host proxy\n  HostName 127.0.0.1\n  ProxyJump " + first + "\nHost *\n  StrictHostKeyChecking no\n"
				require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), ".ssh", "config"), []byte(config), 0o600))
				first = "proxy"
			}
			vpn := startAliasServer(t, nil, nil)
			const grace = DefaultPreferenceGrace
			var events []ConnectionEvent
			start := time.Now()
			win := dialWinner(t, []string{first, vpn.addr}, DialOptions{
				Timeout: time.Minute, Grace: grace,
				OnEvent: func(e ConnectionEvent) {
					if e.Type == EventTrying && e.Alias == vpn.addr {
						assert.GreaterOrEqual(t, time.Since(start), grace)
					}
					events = append(events, e)
				},
			})

			assert.Equal(t, vpn.addr, win.Alias)
			assert.Equal(t, 1, win.Index)
			assert.EqualValues(t, 1, vpn.logins.Load())
			require.Len(t, events, 3)
			assert.Equal(t, EventTrying, events[1].Type)
			assert.Equal(t, "connected via "+vpn.addr+" (fallback)", events[2].Message)
			within(t, 3*time.Second, func() { <-closed })
		})
	}
}

func TestRaceAliases_AllFail_AggregatesEveryAlias(t *testing.T) {
	errLan := stderrors.New("dial lan: connection refused")
	errVpn := stderrors.New("dial vpn: i/o timeout")
	errBackup := &ProbeError{SSHAlias: "backup", Reason: ProbeFailAuth, Cause: stderrors.New("permission denied")}

	dial := func(alias string, _ time.Duration, _ func() error) (*sshutil.Client, time.Duration, error) {
		return nil, 0, map[string]error{"lan": errLan, "vpn": errVpn, "backup": errBackup}[alias]
	}

	var events []ConnectionEvent
	handler := func(e ConnectionEvent) { events = append(events, e) }

	win, err := DialAliases("gpu-box", []string{"lan", "vpn", "backup"}, DialOptions{OnEvent: handler, Dial: dial})
	require.Error(t, err)
	assert.Nil(t, win)

	// Structured error with the same user-facing text as the sequential path.
	assert.Contains(t, err.Error(), "Couldn't connect to 'gpu-box' - tried: lan, vpn, backup")
	assert.Contains(t, err.Error(), "The remote might be offline, or there could be a network/firewall issue.")

	// Every alias failure is aggregated into the cause, not just the last one.
	assert.ErrorIs(t, err, errLan)
	assert.ErrorIs(t, err, errVpn)
	var probeErr *ProbeError
	assert.ErrorAs(t, err, &probeErr)

	// One EventFailed per alias, with categorized ProbeError messages preserved.
	failed := eventsOfType(events, EventFailed)
	require.Len(t, failed, 3)
	failedByAlias := make(map[string]ConnectionEvent, len(failed))
	for _, e := range failed {
		failedByAlias[e.Alias] = e
	}
	assert.Equal(t, "connection failed", failedByAlias["lan"].Message)
	assert.Equal(t, "connection failed", failedByAlias["vpn"].Message)
	assert.Equal(t, "authentication failed", failedByAlias["backup"].Message)
	assert.Len(t, eventsOfType(events, EventConnected), 0)
}

func TestRaceAliases_EventsFirePerAlias(t *testing.T) {
	aliases := []string{"a", "b", "c", "d"}
	dial := func(string, time.Duration, func() error) (*sshutil.Client, time.Duration, error) {
		return nil, 0, stderrors.New("refused")
	}

	var events []ConnectionEvent
	handler := func(e ConnectionEvent) { events = append(events, e) }

	_, err := DialAliases(t.Name(), aliases, DialOptions{OnEvent: handler, Dial: dial})
	require.Error(t, err)

	trying := eventsOfType(events, EventTrying)
	require.Len(t, trying, len(aliases))
	for i, e := range trying {
		assert.Equal(t, aliases[i], e.Alias, "trying events should follow priority order")
	}
	assert.Len(t, eventsOfType(events, EventFailed), len(aliases))
}

func TestRaceAliases_NoAliases(t *testing.T) {
	_, err := DialAliases("empty-host", nil, DialOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "needs at least one SSH connection")
}

func TestRaceAliases_NilHandlerDoesNotPanic(t *testing.T) {
	withSSHHome(t)
	lan := startAliasServer(t, nil, nil)
	win := dialWinner(t, []string{lan.addr}, DialOptions{})
	assert.Equal(t, lan.addr, win.Alias)
}

func TestDialAliases_UsesInjectedDialFunc(t *testing.T) {
	var mu sync.Mutex
	var seenTimeouts []time.Duration

	dial := func(alias string, timeout time.Duration, mayLogIn func() error) (*sshutil.Client, time.Duration, error) {
		mu.Lock()
		seenTimeouts = append(seenTimeouts, timeout)
		mu.Unlock()
		if alias == "dead" {
			return nil, 0, stderrors.New("connection refused")
		}
		if err := mayLogIn(); err != nil {
			return nil, 0, err
		}
		return &sshutil.Client{Host: alias}, 7 * time.Millisecond, nil
	}

	result, err := DialAliases("box", []string{"dead", "alive"}, DialOptions{
		Timeout: 3 * time.Second,
		Grace:   20 * time.Millisecond,
		Dial:    dial,
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.Equal(t, "alive", result.Alias)
	assert.Equal(t, 1, result.Index)
	assert.Equal(t, 7*time.Millisecond, result.Latency)
	require.NotNil(t, result.Client)
	assert.Equal(t, "alive", result.Client.Host)

	mu.Lock()
	defer mu.Unlock()
	for _, timeout := range seenTimeouts {
		assert.Equal(t, 3*time.Second, timeout, "per-alias timeout should be passed through")
	}
}

func TestDialAliases_AllFailStructuredError(t *testing.T) {
	dial := func(alias string, timeout time.Duration, mayLogIn func() error) (*sshutil.Client, time.Duration, error) {
		return nil, 0, categorizeProbeError(alias, stderrors.New("connect: connection refused"))
	}

	_, err := DialAliases("box", []string{"one", "two"}, DialOptions{Dial: dial, Grace: 10 * time.Millisecond})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Couldn't connect to 'box' - tried: one, two")
}

func TestDialAliases_AllFailSuggestion(t *testing.T) {
	hostKeyAdvice := "Host key not trusted: set StrictHostKeyChecking accept-new"
	structured := func(alias string) error {
		return categorizeProbeError(alias, rrerrors.WrapWithCode(
			stderrors.New("knownhosts: key is unknown"), rrerrors.ErrSSH, "handshake failed", hostKeyAdvice))
	}
	generic := "The remote might be offline, or there could be a network/firewall issue."

	tests := []struct {
		name    string
		aliases []string
		err     func(alias string) error
		want    string
	}{
		{"one alias keeps its own advice", []string{"one"}, structured, hostKeyAdvice},
		{"one alias without advice gets the generic text", []string{"one"},
			func(string) error { return stderrors.New("connection refused") }, generic},
		{"several aliases with one reason keep the first one's advice", []string{"one", "two"},
			func(alias string) error {
				return categorizeProbeError(alias, rrerrors.WrapWithCode(
					stderrors.New("knownhosts: key is unknown"), rrerrors.ErrSSH, "handshake failed", "accept the key of "+alias))
			}, "accept the key of one"},
		{"several aliases with different reasons get the generic text", []string{"one", "two"},
			func(alias string) error {
				if alias == "one" {
					return structured(alias)
				}
				return categorizeProbeError(alias, stderrors.New("i/o timeout"))
			}, generic},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dial := func(alias string, _ time.Duration, _ func() error) (*sshutil.Client, time.Duration, error) {
				return nil, 0, tt.err(alias)
			}
			_, err := DialAliases("box", tt.aliases, DialOptions{Dial: dial, Grace: 10 * time.Millisecond})
			var rrErr *rrerrors.Error
			require.ErrorAs(t, err, &rrErr)
			assert.Equal(t, tt.want, rrErr.Suggestion)
		})
	}
}

// eventsOfType filters events by type.
func eventsOfType(events []ConnectionEvent, t ConnectionEventType) []ConnectionEvent {
	var out []ConnectionEvent
	for _, e := range events {
		if e.Type == t {
			out = append(out, e)
		}
	}
	return out
}

// The preferred alias shows its key only after the fallback is already
// authenticating. Hold that login until both keys have been verified.
func TestRaceAliases_LateKeyCannotReplaceAnActiveLogin(t *testing.T) {
	withSSHHome(t)
	loggingIn := make(chan struct{})
	verified := make(chan struct{})
	ended := make(chan error, 1)
	lan := startAliasServer(t, loggingIn, nil)
	vpn := startAliasServer(t, nil, func() error {
		close(loggingIn)
		select {
		case <-verified:
			return nil
		case <-t.Context().Done():
			return t.Context().Err()
		}
	})
	dial := func(alias string, timeout time.Duration, mayLogIn func() error) (*sshutil.Client, time.Duration, error) {
		if alias != lan.addr {
			return uncancelableProbe(alias, timeout, mayLogIn)
		}
		client, latency, err := uncancelableProbe(alias, timeout, func() error {
			close(verified)
			return mayLogIn()
		})
		ended <- err
		return client, latency, err
	}

	win := dialWinner(t, []string{lan.addr, vpn.addr}, DialOptions{Grace: 20 * time.Millisecond, Dial: dial})
	assert.Equal(t, vpn.addr, win.Alias)
	assert.EqualValues(t, 1, vpn.logins.Load())
	select {
	case err := <-ended:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("waiting alias did not end when the fallback won")
	}
	lan.waitForClose(t)
	assert.Zero(t, lan.logins.Load())
}

// Use the non-cancelable dial so the waiting callback and any late client
// have to be released by DialAliases itself.
func uncancelableProbe(alias string, timeout time.Duration, mayLogIn func() error) (*sshutil.Client, time.Duration, error) {
	return probeAndConnectWhen(context.Background(), alias, timeout, 1, false, nil, mayLogIn)
}

func TestRaceAliases_FailedLoginReleasesWaitingAlias(t *testing.T) {
	withSSHHome(t)
	secondStarted := make(chan struct{})
	firstLoggingIn := make(chan struct{})
	secondVerified := make(chan struct{})
	lan := startAliasServer(t, secondStarted, func() error {
		close(firstLoggingIn)
		select {
		case <-secondVerified:
			return stderrors.New("key refused")
		case <-t.Context().Done():
			return t.Context().Err()
		}
	})
	vpn := startAliasServer(t, firstLoggingIn, nil)
	var events []ConnectionEvent
	win := dialWinner(t, []string{lan.addr, vpn.addr}, DialOptions{
		Grace: 20 * time.Millisecond,
		OnEvent: func(e ConnectionEvent) {
			events = append(events, e)
			if e.Type == EventTrying && e.Alias == vpn.addr {
				close(secondStarted)
			}
		},
		Dial: func(alias string, timeout time.Duration, mayLogIn func() error) (*sshutil.Client, time.Duration, error) {
			return uncancelableProbe(alias, timeout, func() error {
				if alias == vpn.addr {
					close(secondVerified)
				}
				return mayLogIn()
			})
		},
	})

	assert.Equal(t, vpn.addr, win.Alias)
	assert.EqualValues(t, 1, lan.logins.Load())
	assert.EqualValues(t, 1, vpn.logins.Load())
	require.Len(t, events, 4)
	assert.Equal(t, EventFailed, events[2].Type)
	assert.Equal(t, "authentication failed", events[2].Message)
	assert.Equal(t, EventConnected, events[3].Type)
	lan.waitForClose(t)
}

func TestRaceAliases_LateLoserIsDrainedAndClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		dial DialFunc
	}{
		{"cancel a stalled handshake", nil},
		{"close a late success", uncancelableProbe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSSHHome(t)
			original := loginTurn
			loginTurn = 200 * time.Millisecond
			t.Cleanup(func() { loginTurn = original })
			release := make(chan struct{})
			lan := startAliasServer(t, nil, func() error {
				select {
				case <-release:
					return nil
				case <-t.Context().Done():
					return t.Context().Err()
				}
			})
			vpn := startAliasServer(t, nil, nil)
			start := time.Now()

			win := dialWinner(t, []string{lan.addr, vpn.addr}, DialOptions{
				Grace: time.Minute, Dial: tc.dial,
			})
			assert.GreaterOrEqual(t, time.Since(start), loginTurn)
			assert.Equal(t, vpn.addr, win.Alias)
			assert.EqualValues(t, 1, lan.logins.Load())
			assert.EqualValues(t, 1, vpn.logins.Load())
			close(release)
			lan.waitForClose(t)
			assert.Zero(t, vpn.closed.Load(), "the winning connection stays open")
		})
	}
}

func TestRaceAliases_ChangedKeyFallsBack(t *testing.T) {
	withSSHHome(t)
	lan := startAliasServer(t, nil, nil)
	vpn := startAliasServer(t, nil, nil)
	sshDir := filepath.Join(os.Getenv("HOME"), ".ssh")
	oldKey, err := ssh.NewSignerFromKey(newKey(t))
	require.NoError(t, err)
	old := knownhosts.Line([]string{knownhosts.Normalize(lan.addr)}, oldKey.PublicKey())
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "known_hosts"), []byte(old+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "config"), []byte("Host *\n  StrictHostKeyChecking accept-new\n"), 0o600))

	var events []ConnectionEvent
	win := dialWinner(t, []string{refusedAddress(t), lan.addr, vpn.addr}, DialOptions{
		Grace:   time.Minute,
		OnEvent: func(e ConnectionEvent) { events = append(events, e) },
	})
	assert.Equal(t, vpn.addr, win.Alias)
	assert.Equal(t, 2, win.Index)
	failed := eventsOfType(events, EventFailed)
	require.Len(t, failed, 2)
	var mismatch *sshutil.HostKeyMismatchError
	assert.ErrorAs(t, failed[1].Error, &mismatch)
	assert.Equal(t, "host key verification failed", failed[1].Message)
	assert.Zero(t, lan.logins.Load())
	assert.EqualValues(t, 1, vpn.logins.Load())
}

func TestRaceAliases_AllFailKeepsRefusalAndAuthentication(t *testing.T) {
	withSSHHome(t)
	vpn := startAliasServer(t, nil, func() error { return stderrors.New("key refused") })
	refused := refusedAddress(t)
	_, err := DialAliases("mini", []string{refused, vpn.addr}, DialOptions{})
	require.Error(t, err)
	assert.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH))
	assert.Contains(t, err.Error(), "probe "+refused+" failed: connection refused")
	assert.Contains(t, err.Error(), "probe "+vpn.addr+" failed: authentication failed")
	assert.EqualValues(t, 1, vpn.logins.Load())
}

func TestRaceAliases_EarliestWaitingAliasGetsNextTurn(t *testing.T) {
	now := time.Now()
	race := aliasRace{{phase: waiting}, {phase: waiting}, {phase: loggingIn, until: now.Add(loginTurn)}}
	index, wake := race.next(now)
	assert.Equal(t, -1, index, "the active login keeps its turn")
	assert.Equal(t, now.Add(loginTurn), wake)
	index, _ = race.next(wake)
	assert.Equal(t, 0, index, "the first waiting alias gets a turn when a login stalls")
	race[2].phase = failed
	index, _ = race.next(now)
	assert.Equal(t, 0, index, "the first waiting alias gets a turn after a failure")
}

func TestDialAliases_ContextEndsTheDial(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var events []ConnectionEvent
	_, err := DialAliases("box", []string{"lan", "vpn"}, DialOptions{
		Context: ctx,
		OnEvent: func(e ConnectionEvent) { events = append(events, e) },
		Dial: func(string, time.Duration, func() error) (*sshutil.Client, time.Duration, error) {
			cancel()
			return nil, 0, ctx.Err()
		},
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
	require.Len(t, events, 1, "a stopped dial isn't a failure, and the next alias isn't tried")
	assert.Equal(t, EventTrying, events[0].Type)
}
