package lock

// A join that the host killed may have put the run on the host. Until that's
// cleaned up, the run would find itself there and wait for its own slot.

import (
	"sync"

	"github.com/rileyhilliard/rr/internal/config"
)

// failedJoin is a run of this process that may be on a host although its join
// failed.
type failedJoin struct {
	runDir   string
	infoJSON []byte // as the join wrote it, so that no later run is taken for it
}

// failedJoins has the failed joins that aren't cleaned up yet, by host and lock
// directory. It outlives one try, because a run that goes from host to host
// starts a new one each time.
var failedJoins sync.Map

type joinPlace struct{ host, lockDir string }

func (a *asker) joinPlace(cfg config.LockConfig) joinPlace {
	return joinPlace{host: a.conn.Name, lockDir: LockDir(cfg)}
}

// leaveIfJoined cleans up after a join that failed without saying how far it
// got. What doesn't work now is left to the next try.
func (a *asker) leaveIfJoined(cfg config.LockConfig, runDir string, infoJSON []byte) {
	failedJoins.Store(a.joinPlace(cfg), failedJoin{runDir: runDir, infoJSON: infoJSON})
	if err := a.leaveFailedJoin(cfg); err != nil {
		debugf("couldn't clean up %s after a failed join: %v", runDir, err)
	}
}

// leaveFailedJoin takes this process's failed join off the host, if there is one.
// A host that stopped answering isn't asked: the run there goes stale. Errors are
// those of leaveShared.
func (a *asker) leaveFailedJoin(cfg config.LockConfig) error {
	left, ok := failedJoins.Load(a.joinPlace(cfg))
	if !ok || a.noAnswer != nil {
		return nil
	}
	join := left.(failedJoin)
	if _, err := a.leaveShared(cfg, join.runDir, join.infoJSON); err != nil {
		return err
	}
	failedJoins.Delete(a.joinPlace(cfg))
	return nil
}
