package sync

import (
	"os/exec"
	"strings"

	"github.com/rileyhilliard/rr/internal/errors"
)

// FindRsync locates the rsync binary on the local system.
// Returns the full path to rsync or an error if not found.
func FindRsync() (string, error) {
	path, err := exec.LookPath("rsync")
	if err != nil {
		return "", errors.New(errors.ErrDependency,
			"rsync isn't installed locally",
			"Grab it with: brew install rsync (macOS) or apt install rsync (Linux)")
	}
	return path, nil
}

// Version returns the rsync version string from the local installation.
func Version() (string, error) {
	rsyncPath, err := FindRsync()
	if err != nil {
		return "", err
	}

	cmd := exec.Command(rsyncPath, "--version")
	out, err := cmd.Output()
	if err != nil {
		return "", errors.WrapWithCode(err, errors.ErrSync,
			"Couldn't get rsync version",
			"Make sure rsync is installed correctly.")
	}

	// First line typically contains version info like:
	// "rsync  version 3.2.7  protocol version 31"
	lines := strings.Split(string(out), "\n")
	if len(lines) > 0 {
		return strings.TrimSpace(lines[0]), nil
	}

	return "", errors.New(errors.ErrSync,
		"Couldn't parse the rsync version output",
		"Try running 'rsync --version' to check your installation.")
}
