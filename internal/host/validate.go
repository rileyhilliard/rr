package host

import "github.com/rileyhilliard/rr/internal/errors"

// ValidateConnectionForLock validates a connection for lock operations.
// Returns a lock-specific error message.
func ValidateConnectionForLock(conn *Connection) error {
	if conn == nil || conn.Client == nil {
		return errors.New(errors.ErrLockFailed,
			"Can't grab the lock without a connection",
			"Connect to the remote host first.")
	}
	return nil
}

// HasClient returns true if the connection has an active SSH client.
// This is a simple check useful for boolean contexts (like isAlive checks).
func HasClient(conn *Connection) bool {
	return conn != nil && conn.Client != nil
}
