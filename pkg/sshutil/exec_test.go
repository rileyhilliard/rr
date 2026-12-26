package sshutil

import (
	"context"
	stderrors "errors"
	"io"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// TestWaitResult - a session that ends without an exit status (a dropped
// connection) used to come back as exit -1 with no error, so callers couldn't
// say what happened.
func TestWaitResult(t *testing.T) {
	t.Run("clean exit", func(t *testing.T) {
		code, err := waitResult(nil)
		assert.Equal(t, 0, code)
		assert.NoError(t, err)
	})

	t.Run("dropped connection", func(t *testing.T) {
		code, err := waitResult(&ssh.ExitMissingError{})
		assert.Equal(t, -1, code)
		assert.True(t, errors.IsCode(err, errors.ErrSSH))
		assert.True(t, IsConnectionLost(err), "the wrapped error still identifies a lost connection")
	})

	t.Run("connection found dead between commands", func(t *testing.T) {
		err := errors.WrapWithCode(ErrConnectionLost, errors.ErrSSH, "Lost the connection", "")
		assert.True(t, IsConnectionLost(err))
	})

	t.Run("output write failure", func(t *testing.T) {
		code, err := waitResult(stderrors.New("write /tmp/out: no space left on device"))
		assert.Equal(t, -1, code)
		assert.True(t, errors.IsCode(err, errors.ErrExec))
		assert.False(t, IsConnectionLost(err))
	})
}

// A command that ignores SIGINT is killed when its deadline passes, since
// closing the session would leave it running on the host. A cancel (Ctrl+C)
// only interrupts it, so its cleanup can finish.
func TestExecStreamContext_StopsCommand(t *testing.T) {
	old := interruptGrace
	interruptGrace = 50 * time.Millisecond
	t.Cleanup(func() { interruptGrace = old })

	tests := []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		wantErr error
		want    []string
	}{
		{
			name: "deadline",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 50*time.Millisecond)
			},
			wantErr: context.DeadlineExceeded,
			want:    []string{"INT", "KILL"},
		},
		{
			name: "cancel",
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(50*time.Millisecond, cancel)
				return ctx, cancel
			},
			wantErr: context.Canceled,
			want:    []string{"INT"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, srv := startTTYServer(t, func(s *ttyServer, _ string, _ ssh.Channel) uint32 {
				<-s.closed // ignores signals
				return 0
			})
			ctx, cancel := tt.ctx()
			defer cancel()

			code, err := client.ExecStreamContext(ctx, "sleep infinity", io.Discard, io.Discard)
			assert.Equal(t, 130, code)
			require.ErrorIs(t, err, tt.wantErr)

			withTimeout(t, "the server to see the session close", func() { <-srv.closed })
			close(srv.signals)
			var got []string
			for sig := range srv.signals {
				got = append(got, sig)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
