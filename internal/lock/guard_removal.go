package lock

// Keeps the directories of the other runs on a shared host from being cleaned up.

import (
	"fmt"

	"github.com/rileyhilliard/rr/internal/lock/script"
)

// GuardRemoval makes removal, a script which moves the directory target out of the way,
// safe on a shared host. The result runs removal only if no other run works in
// target, inside it or around it, and no run can begin to while removal runs. If
// one does, or that can't be told in time, it exits with inUse. It also does for
// a directory that this run works in or that contains it, and when this run has
// lost the host. removal and the result are for sh. target is an absolute path in
// shell syntax, quoted, so it can use removal's parameters. It's removal itself
// when the host isn't shared.
//
// Everyone who wants to join or leave waits while removal runs, so it has to be
// quick. Otherwise the result exits as removal does, or with a reason on stderr
// when the host can't write in lock.dir.
func (l *Lock) GuardRemoval(target, removal string, inUse int) string {
	if l == nil {
		return removal
	}
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	dir, shared := l.place()
	if !shared {
		return removal
	}
	holder, err := l.Info.Marshal()
	if err != nil {
		debugf("removing nothing on a shared host: %v", err)
		return fmt.Sprintf("exit %d", inUse)
	}
	return on(l.cfg).GuardRemoval(script.Run{Dir: dir, Info: holder}, target, removal, inUse)
}
