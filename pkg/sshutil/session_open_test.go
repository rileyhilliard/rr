package sshutil

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// hungServer answers no request to open a session until opens is closed. ended
// gets a value for each session the client closed without running a command.
func hungServer(t *testing.T) (client *Client, opens chan struct{}, ended chan struct{}) {
	t.Helper()
	opens, ended = make(chan struct{}), make(chan struct{}, 8)
	client = serveSSH(t, func() bool { <-opens; return true }, func(ch ssh.Channel, reqs <-chan *ssh.Request) {
		ran := false
		for req := range reqs {
			if req.Type != "exec" {
				_ = req.Reply(false, nil)
				continue
			}
			ran = true
			_ = req.Reply(true, nil)
			_, _ = io.WriteString(ch, "ok")
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			_ = ch.Close()
		}
		if !ran {
			ended <- struct{}{}
		}
	})
	return client, opens, ended
}

func shortenSessionOpenLimit(t *testing.T, limit time.Duration) {
	t.Helper()
	old := sessionOpenLimit
	sessionOpenLimit = limit
	t.Cleanup(func() { sessionOpenLimit = old })
}

func TestSessionOpen_HungHostDoesntBlockACommand(t *testing.T) {
	shortenSessionOpenLimit(t, 50*time.Millisecond)
	client, opens, ended := hungServer(t)

	var err error
	withTimeout(t, "Exec to give up", func() { _, _, _, err = client.Exec("true") })
	require.ErrorIs(t, err, ErrNoAnswer)
	assert.False(t, IsConnectionLost(err), "the connection is still there")

	// The host recovers: the connection still works, and the session nobody
	// wants any more doesn't stay open.
	close(opens)
	withTimeout(t, "the abandoned session to close", func() { <-ended })
	var stdout []byte
	withTimeout(t, "a command on the recovered host", func() { stdout, _, _, err = client.Exec("true") })
	require.NoError(t, err)
	assert.Equal(t, "ok", string(stdout))
}

func TestSessionOpen_StopsWhenTheContextEnds(t *testing.T) {
	runs := map[string]func(ctx context.Context, c *Client) (int, error){
		"ExecStreamContext": func(ctx context.Context, c *Client) (int, error) {
			return c.ExecStreamContext(ctx, "true", io.Discard, io.Discard)
		},
		"ExecTTYContext": func(ctx context.Context, c *Client) (int, error) {
			return c.ExecTTYContext(ctx, "true", TTYOptions{Output: io.Discard})
		},
	}
	for name, run := range runs {
		t.Run(name, func(t *testing.T) {
			client, opens, _ := hungServer(t) // with the real limit, longer than withTimeout allows
			defer close(opens)
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(20*time.Millisecond, cancel)

			var code int
			var err error
			withTimeout(t, "the command to stop", func() { code, err = run(ctx, client) })

			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, 130, code)
		})
	}
}

// When the host refuses a session, rr asks for a sign of life before it tries
// again. A host that hangs at that point has to be given up as well.
func TestSessionOpen_HangsAfterARefusal(t *testing.T) {
	shortenSessionOpenLimit(t, 50*time.Millisecond)
	refused := false
	hang := make(chan struct{})
	defer close(hang)
	client := serveSSH(t, func() bool {
		if refused {
			<-hang
		}
		refused = true
		return false
	}, func(ssh.Channel, <-chan *ssh.Request) {})

	var err error
	withTimeout(t, "Exec to give up", func() { _, _, _, err = client.Exec("true") })

	assert.ErrorIs(t, err, ErrNoAnswer)
}
