package sshutil

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh/agent"
)

func TestDialWhen_RefusedTurnPreventsLogin(t *testing.T) {
	var logins atomic.Int32
	routes[0].configure(t, startSSHServer(t, func() { logins.Add(1) }))
	denied := errors.New("another alias connected")

	client, err := DialWhen("target", 5*time.Second, func() error { return denied })
	if client != nil {
		t.Cleanup(func() { client.Close() })
	}

	assert.ErrorIs(t, err, denied)
	assert.Nil(t, client)
	assert.Zero(t, logins.Load(), "the server must see no authentication attempt")
}

func TestDialWhen_UntrustedKeyDoesNotAskForATurn(t *testing.T) {
	hostKeyTarget(t, "  StrictHostKeyChecking yes\n")
	var calls atomic.Int32

	_, err := DialWhen("target", 5*time.Second, func() error {
		calls.Add(1)
		return nil
	})

	require.ErrorContains(t, err, "Host key not trusted")
	assert.Zero(t, calls.Load())
}

func TestDialWhen_WaitingUsesNeitherTimeout(t *testing.T) {
	const limit = 300 * time.Millisecond
	setAuthTimeout(t, limit)
	var calls, logins atomic.Int32
	routes[0].configure(t, startSSHServer(t, func() { logins.Add(1) }))

	client, err := DialWhen("target", limit, func() error {
		calls.Add(1)
		// Both limits would have elapsed by the time this turn starts.
		<-time.After(2 * limit)
		return nil
	})
	require.NoError(t, err)
	defer client.Close()

	// The server's low rekey threshold makes these requests check the key again.
	for range 5 {
		_, _, err := client.SendRequest("ping", true, nil)
		require.NoError(t, err)
	}
	assert.EqualValues(t, 1, logins.Load())
	assert.EqualValues(t, 1, calls.Load(), "rekeying must not ask for a second turn")
}

func TestDialWhenContext_CancelReleasesAgent(t *testing.T) {
	for _, phase := range []string{"listing keys", "signing"} {
		t.Run(phase, func(t *testing.T) {
			routes[0].configure(t, startSSHServer(t, func() {}))
			t.Setenv("RR_TEST_SSH_KEY", "")
			prompt := newUnansweredPrompt()
			t.Setenv("SSH_AUTH_SOCK", startAgent(t, func(k agent.Agent, conn net.Conn) agent.Agent {
				if phase == "listing keys" {
					close(prompt.shown)
					return &unlistedAgent{Agent: k, conn: conn}
				}
				return &promptingAgent{Agent: k, conn: conn, prompt: prompt}
			}))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ended := make(chan error, 1)
			go func() {
				_, err := DialWhenContext(ctx, "target", time.Minute, nil)
				ended <- err
			}()

			receive(t, prompt.shown, "the agent to start "+phase)
			cancel()
			select {
			case err := <-ended:
				assert.ErrorIs(t, err, context.Canceled)
			case <-time.After(3 * time.Second):
				t.Fatal("canceled dial still waiting for the agent")
			}
			if phase == "signing" {
				receive(t, prompt.hungUp, "the canceled dial to hang up on the agent")
			}
		})
	}
}

// delayedCallbacks lets the dial see cancellation before its close callback runs.
type delayedCallbacks struct {
	context.Context
	callbacks context.Context
}

// Hide the parent so context.AfterFunc uses our scheduler.
func (delayedCallbacks) Value(any) any { return nil }

func (c delayedCallbacks) AfterFunc(f func()) func() bool {
	return context.AfterFunc(c.callbacks, f)
}

func TestDialWhenContext_CancelBeforeTransportClose(t *testing.T) {
	routes[0].configure(t, startSSHServer(t, func() {}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	callbacks, release := context.WithCancel(t.Context())
	defer release()

	_, err := DialWhenContext(delayedCallbacks{ctx, callbacks}, "target", time.Minute, func() error {
		cancel()
		return errors.New("login refused")
	})
	require.ErrorIs(t, err, context.Canceled)
}
