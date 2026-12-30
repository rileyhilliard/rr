package host

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rrerrors "github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/pkg/sshutil"
	sshtesting "github.com/rileyhilliard/rr/pkg/sshutil/testing"
)

// hungClient answers no command until answer is closed.
type hungClient struct {
	*sshtesting.MockClient
	answer chan struct{}
	asked  atomic.Int32
	closed atomic.Bool
}

func (c *hungClient) Exec(string) (stdout, stderr []byte, exitCode int, err error) {
	c.asked.Add(1)
	<-c.answer
	return []byte("late"), nil, 0, nil
}

func (c *hungClient) Close() error {
	c.closed.Store(true)
	return nil
}

func hungConnection(t *testing.T) (*Connection, *hungClient) {
	t.Helper()
	client := &hungClient{MockClient: sshtesting.NewMockClient("box"), answer: make(chan struct{})}
	return &Connection{Name: "box", Client: client}, client
}

func TestAsk_ReturnsTheAnswerAsItIs(t *testing.T) {
	client := sshtesting.NewMockClient("box")
	client.SetCommandResponse("fails", sshtesting.CommandResponse{Stderr: []byte("no"), ExitCode: 3})
	broken := errors.New("broken pipe")
	client.SetCommandResponse("breaks", sshtesting.CommandResponse{Error: broken})
	conn := &Connection{Name: "box", Client: client}

	answer, err := conn.Ask(t.Context(), time.Minute, "fails")
	require.NoError(t, err)
	assert.Equal(t, "no", string(answer.Stderr))
	assert.Equal(t, 3, answer.ExitCode)

	_, err = conn.Ask(t.Context(), time.Minute, "breaks")
	assert.Equal(t, broken, err)

	_, err = conn.Ask(t.Context(), time.Minute, "fails")
	assert.NoError(t, err, "a command that failed says nothing about the next one")
}

func TestAsk_HungHostCostsOneLimit(t *testing.T) {
	conn, client := hungConnection(t)
	defer close(client.answer)

	_, err := conn.Ask(t.Context(), 20*time.Millisecond, "true")

	require.ErrorIs(t, err, sshutil.ErrNoAnswer)
	assert.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH), "got %v", err)
	assert.Contains(t, err.Error(), "'box' didn't answer within 20ms")
	assert.True(t, client.closed.Load(), "the connection is closed")

	_, again := conn.Ask(t.Context(), time.Hour, "true")
	assert.Equal(t, err, again)
	assert.EqualValues(t, 1, client.asked.Load(), "the second question never reached the host")
}

func TestAsk_ContextEnds(t *testing.T) {
	t.Run("a command that finishes soon after still counts", func(t *testing.T) {
		conn, client := hungConnection(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		time.AfterFunc(20*time.Millisecond, func() { close(client.answer) })

		answer, err := conn.Ask(ctx, time.Minute, "true")

		require.NoError(t, err)
		assert.Equal(t, "late", string(answer.Stdout))
		assert.False(t, client.closed.Load())
	})

	t.Run("one that doesn't is given up long before the limit", func(t *testing.T) {
		defer SetStopGraceForTesting(20 * time.Millisecond)()
		conn, client := hungConnection(t)
		defer close(client.answer)
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan error, 1)
		go func() {
			_, err := conn.Ask(ctx, time.Hour, "true")
			stopped <- err
		}()
		require.Eventually(t, func() bool { return client.asked.Load() == 1 }, 5*time.Second, time.Millisecond)
		cancel()

		select {
		case err := <-stopped:
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorIs(t, err, sshutil.ErrNoAnswer)
			assert.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("still waiting for the host")
		}

		// The next caller wasn't stopped. It has a host that doesn't answer.
		_, err := conn.Ask(t.Context(), time.Hour, "true")
		require.NotErrorIs(t, err, context.Canceled)
		assert.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH), "got %v", err)
		assert.Contains(t, err.Error(), "'box' didn't answer within 20ms")
	})
}

// The SSH client gives up on opening a session by itself, before the limit.
// The caller still gets the error that names the host, and Ctrl+C is still
// Ctrl+C.
func TestAsk_ClientGivesUpFirst(t *testing.T) {
	gaveUp := rrerrors.WrapWithCode(sshutil.ErrNoAnswer, rrerrors.ErrSSH, "No session", "")
	newConnection := func() *Connection {
		client := sshtesting.NewMockClient("box")
		client.SetCommandResponse("true", sshtesting.CommandResponse{Error: gaveUp})
		return &Connection{Name: "box", Client: client}
	}

	_, err := newConnection().Ask(t.Context(), time.Minute, "true")
	require.ErrorIs(t, err, sshutil.ErrNoAnswer)
	assert.Contains(t, err.Error(), "'box' didn't answer")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = newConnection().Ask(ctx, time.Minute, "true")
	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, rrerrors.IsCode(err, rrerrors.ErrInterrupted), "got %v", err)
}

func TestAwait_LeavesTheConnectionOpen(t *testing.T) {
	conn, client := hungConnection(t)

	_, err := Await(t.Context(), 20*time.Millisecond, func() (int, error) {
		_, _, code, err := conn.Client.Exec("true")
		return code, err
	})
	require.ErrorIs(t, err, sshutil.ErrNoAnswer)
	assert.False(t, client.closed.Load())

	close(client.answer)
	answer, err := conn.Ask(t.Context(), time.Minute, "true")
	require.NoError(t, err)
	assert.Equal(t, "late", string(answer.Stdout))
}

// A command may take as long as it needs while the connection answers.
func TestAskWhileAlive(t *testing.T) {
	defer SetAliveChecksForTesting(time.Millisecond, 20*time.Millisecond)()

	t.Run("waits for a slow command", func(t *testing.T) {
		conn, client := hungConnection(t)
		time.AfterFunc(100*time.Millisecond, func() { close(client.answer) })

		answer, err := conn.AskWhileAlive("rm -rf big")

		require.NoError(t, err)
		assert.Equal(t, "late", string(answer.Stdout))
		assert.False(t, client.closed.Load())
	})

	t.Run("gives up when the connection stops answering", func(t *testing.T) {
		conn, client := hungConnection(t)
		defer close(client.answer)
		conn.Client = silentClient{client}

		_, err := conn.AskWhileAlive("rm -rf big")

		require.ErrorIs(t, err, sshutil.ErrNoAnswer)
		assert.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH), "got %v", err)
		assert.True(t, client.closed.Load(), "the connection is closed")
		_, again := conn.AskWhileAlive("true")
		assert.Equal(t, err, again)
		assert.EqualValues(t, 1, client.asked.Load(), "the second question never reached the host")
	})
}

// The client gives up by itself when the host won't open a session.
func TestAskWhileAlive_ClientSaysNoAnswer(t *testing.T) {
	client := sshtesting.NewMockClient("box")
	client.SetCommandResponse("rm -rf big", sshtesting.CommandResponse{Error: sshutil.ErrNoAnswer})
	conn := &Connection{Name: "box", Client: client}

	_, err := conn.AskWhileAlive("rm -rf big")

	assert.True(t, rrerrors.IsCode(err, rrerrors.ErrSSH), "got %v", err)
	assert.Contains(t, err.Error(), "'box' didn't answer")
	_, _, reqErr := client.SendRequest("ping", true, nil)
	assert.Error(t, reqErr, "the connection is closed")
	_, again := conn.AskWhileAlive("true")
	assert.Equal(t, err, again)
}

// silentClient doesn't answer keepalives until answer is closed.
type silentClient struct{ *hungClient }

func (c silentClient) SendRequest(string, bool, []byte) (accepted bool, reply []byte, err error) {
	<-c.answer
	return true, nil, nil
}
