package sshutil

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestFirstAnswer(t *testing.T) {
	for _, path := range []string{"exec", "within", "stream", "tty"} {
		for _, answer := range []string{"stdout", "stderr", "nonzero", "success"} {
			t.Run(path+"/"+answer, func(t *testing.T) {
				release := make(chan struct{})
				finish := sync.OnceFunc(func() { close(release) })
				defer finish()
				c, _ := startTTYServer(t, func(_ *ttyServer, _ string, ch ssh.Channel) uint32 {
					switch answer {
					case "nonzero":
						return 17
					case "success":
						return 0
					case "stdout":
						_, _ = io.WriteString(ch, "partial") // the test fails if the client never sees it
					case "stderr":
						_, _ = io.WriteString(ch.Stderr(), "partial") // likewise for stderr
					}
					<-release
					return 0
				})
				var answers, closed atomic.Int32
				first := make(chan struct{})
				c.OnFirstAnswer(func() {
					if answers.Add(1) == 1 {
						close(first)
					}
				}, func() { closed.Add(1) })
				done := make(chan error, 1)
				go func() { done <- runAnswerCommand(t.Context(), c, path) }()
				select {
				case <-first:
				case <-time.After(ttyTestTimeout):
					t.Fatal("no answer while the command held its output open or after a quiet exit")
				}
				finish()
				select {
				case err := <-done:
					require.NoError(t, err)
				case <-time.After(ttyTestTimeout):
					t.Fatal("command never finished after its answer")
				}
				require.NoError(t, c.Close())
				assert.EqualValues(t, 1, answers.Load())
				assert.Zero(t, closed.Load())
			})
		}
	}
}

func runAnswerCommand(ctx context.Context, c *Client, path string) error {
	var err error
	switch path {
	case "exec":
		_, _, _, err = c.Exec("command")
	case "within":
		c.execWithin(time.Minute, "command")
	case "stream":
		_, err = c.ExecStreamContext(context.Background(), "command", nil, nil)
	case "tty":
		_, err = c.ExecTTYContext(ctx, "command", TTYOptions{})
	}
	return err
}

func TestFirstAnswerMissing(t *testing.T) {
	c := serveSSH(t, func() bool { return false }, nil)
	var answers, closed atomic.Int32
	c.OnFirstAnswer(func() { answers.Add(1) }, func() { closed.Add(1) })
	_, _, _, err := c.Exec("never started")
	require.Error(t, err)
	require.NoError(t, c.Close())
	_ = c.Close() // a second close mustn't report the same login twice
	assert.Zero(t, answers.Load())
	assert.EqualValues(t, 1, closed.Load())
}
