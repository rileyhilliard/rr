//go:build !windows

package cli

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// A force-quit would end the test binary with exit code 130.
func TestForceQuitOnNextStop_IgnoresTheSameStop(t *testing.T) {
	signals := make(chan os.Signal, 2)
	signals <- syscall.SIGTERM
	signals <- syscall.SIGCONT
	time.AfterFunc(2*stopRepeat, func() { close(signals) })
	forceQuitOnNextStop(signals)
}
