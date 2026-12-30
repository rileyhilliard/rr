package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// stopRepeat is how long the same stop can take to arrive twice. GNU timeout
// signals rr and then its whole process group, so rr gets two SIGTERMs.
const stopRepeat = 100 * time.Millisecond

// forceQuitOnNextStop is for after the first signal, while rr winds down. It
// returns when signals is closed.
func forceQuitOnNextStop(signals <-chan os.Signal) {
	first := time.Now()
	for range signals {
		if time.Since(first) >= stopRepeat {
			forceQuit()
		}
	}
}

// stopContext returns a context for a command without a workflow, such as rr
// sync. It ends on Ctrl+C or SIGTERM, so the command can clean up. A second
// signal, later than stopRepeat, ends the process, for a host that hangs. Call
// release when the cleanup is done.
func stopContext() (ctx context.Context, release context.CancelFunc) {
	ctx, release = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, func() {
		time.Sleep(stopRepeat)
		release()
	})
	return ctx, release
}
