//go:build !windows

package cli

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// Under sudo with root's umask at 077, the new binary must still be one that
// other users can run. The umask belongs to the process, so this test can't
// run in parallel.
func TestUpdateInstallsExecutableForEveryoneUnderStrictUmask(t *testing.T) {
	binaryPath := installOldBinary(t, 0o755)
	release := verifiedRelease(t, "rr")
	previous := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(previous) })

	require.NoError(t, forceUpdate(t, release, binaryPath))

	assertUpdated(t, binaryPath)
}
