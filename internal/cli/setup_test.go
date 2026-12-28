package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// Setup offers to copy the key when the host refuses it. When authentication
// only ran out of time the host may accept the key already, so setup reports
// the dial's error, with its advice to look for the agent's prompt.
func TestSetup_AuthenticationFailures(t *testing.T) {
	tests := []struct {
		name    string
		cause   error
		wantErr bool
	}{
		{"unfinished", fmt.Errorf("%w: box answered", sshutil.ErrAuthUnfinished), true},
		{"refused", fmt.Errorf("ssh: unable to authenticate"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			require.NoError(t, os.MkdirAll(filepath.Join(home, ".ssh"), 0o700))
			for _, name := range []string{"id_ed25519", "id_ed25519.pub"} {
				require.NoError(t, os.WriteFile(filepath.Join(home, ".ssh", name), []byte("test key"), 0o600))
			}

			err := Setup(SetupOptions{
				Host:           "box",
				NonInteractive: true,
				Probe: func(alias string, _ time.Duration) (time.Duration, error) {
					return 0, &host.ProbeError{SSHAlias: alias, Reason: host.ProbeFailAuth,
						Cause: errors.WrapWithCode(tt.cause, errors.ErrSSH, "Dial failed", "the dial's advice")}
				},
			})

			if !tt.wantErr {
				require.NoError(t, err, "setup shows how to copy the key")
				return
			}
			require.ErrorIs(t, err, sshutil.ErrAuthUnfinished)
			assert.Contains(t, err.Error(), "the dial's advice")
		})
	}
}
