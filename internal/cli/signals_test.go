//go:build !windows

package cli

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A force-quit would end the test binary with exit code 130.
func TestForceQuitOnNextStop_IgnoresTheSameStop(t *testing.T) {
	signals := make(chan os.Signal, 2)
	signals <- syscall.SIGTERM
	signals <- syscall.SIGCONT
	time.AfterFunc(2*stopRepeat, func() { close(signals) })
	forceQuitOnNextStop(signals)
}

// The same stop arriving twice leaves time to clean up. A later one ends the
// process, for a host that hangs.
func TestStopContext_ALaterSecondSignalEndsTheProcess(t *testing.T) {
	if os.Getenv("RR_TEST_STOP_CONTEXT") != "" {
		ctx, release := stopContext()
		defer release()
		fmt.Println("ready")
		<-ctx.Done()
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(3 * stopRepeat)
		fmt.Println("cleaning up")
		time.Sleep(20 * time.Second) // a cleanup that hangs
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), "RR_TEST_STOP_CONTEXT=1")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	lines := bufio.NewScanner(stdout)
	for _, want := range []string{"ready", "cleaning up"} {
		require.True(t, lines.Scan(), "the process ended before %q", want)
		require.Equal(t, want, lines.Text())
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	}
	assert.False(t, lines.Scan(), "the cleanup went on: %q", lines.Text())
	_ = cmd.Wait()
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	assert.Equal(t, syscall.SIGTERM, status.Signal())
}
