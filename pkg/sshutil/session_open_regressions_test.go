package sshutil

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionOpen_AlreadyCanceled(t *testing.T) {
	client, opens, _ := hungServer(t)
	close(opens)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	session, err := client.openSession(ctx)

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, session)
}

func TestSessionOpen_ReportsHungHost(t *testing.T) {
	shortenSessionOpenLimit(t, 50*time.Millisecond)
	runs := map[string]func(*Client) (int, error){
		"Exec": func(c *Client) (int, error) {
			_, _, code, err := c.Exec("true")
			return code, err
		},
		"ExecStreamContext": func(c *Client) (int, error) {
			return c.ExecStreamContext(t.Context(), "true", io.Discard, io.Discard)
		},
		"ExecTTYContext": func(c *Client) (int, error) {
			return c.ExecTTYContext(t.Context(), "true", TTYOptions{Output: io.Discard})
		},
	}
	for name, run := range runs {
		t.Run(name, func(t *testing.T) {
			client, opens, _ := hungServer(t)
			defer close(opens)

			var code int
			var err error
			withTimeout(t, "the session open to time out", func() { code, err = run(client) })

			require.ErrorIs(t, err, ErrNoAnswer)
			assert.Equal(t, -1, code)
			var failure *errors.Error
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, errors.ErrSSH, failure.Code)
			assert.Equal(t, "The host didn't open a session within 50ms", failure.Message)
			assert.Contains(t, failure.Suggestion, "accepts SSH connections but may be hung or overloaded")
		})
	}
}
