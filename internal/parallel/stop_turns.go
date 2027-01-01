package parallel

import (
	"context"
	"sync"
	"time"
)

// This file stops the commands of one host one after another. Stopping one over
// SSH opens another session on the connection, to list its processes. With
// several subtasks on a host the connection is close to the 10 sessions sshd
// allows, and a command whose processes can't be listed leaves some behind.

// stopTurnLength is how long a command that's told to stop keeps the others
// waiting for their turn. Most are over by then, and one that cleans up for
// longer needs no further session for a while. It's no divisor of the SSH
// client's 3s grace, or the last look at one command would meet the first at
// another.
const stopTurnLength = 700 * time.Millisecond

// stopTurns hands out the turns of one host's commands.
type stopTurns struct {
	once sync.Once
	turn chan struct{} // has a value in it while it's a command's turn
}

// inTurn returns a context for one command that ends as ctx does, but not
// before it's the command's turn. Call over once the command has ended.
func (t *stopTurns) inTurn(ctx context.Context) (turn context.Context, over func()) {
	if ctx.Err() != nil {
		return ctx, func() {}
	}
	t.once.Do(func() { t.turn = make(chan struct{}, 1) })
	turnCtx := &turnContext{Context: ctx, done: make(chan struct{})}
	ended := make(chan struct{})
	cancelWait := context.AfterFunc(ctx, func() {
		t.turn <- struct{}{}
		defer func() { <-t.turn }()
		close(turnCtx.done)
		select {
		case <-ended:
		case <-time.After(stopTurnLength):
		}
	})
	return turnCtx, func() {
		cancelWait()
		close(ended)
	}
}

// turnContext is its parent, except that it ends when done is closed.
type turnContext struct {
	context.Context
	done chan struct{}
}

func (c *turnContext) Done() <-chan struct{} { return c.done }

// Err is the parent's error once the turn has come.
func (c *turnContext) Err() error {
	select {
	case <-c.done:
		return c.Context.Err()
	default:
		return nil
	}
}
