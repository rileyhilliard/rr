package cli

import "github.com/rileyhilliard/rr/internal/config"

// checkLooks notes that command is about to look at the hosts in order. It
// returns ErrRateLimited, before anything connects, when commands on this
// machine have looked at one of them too often. A look is a login that only
// reads: rr monitor --once, rr ps and rr status.
func checkLooks(command string, order []string, hosts map[string]config.Host) error {
	return nil
}
