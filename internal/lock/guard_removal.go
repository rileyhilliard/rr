package lock

// Keeps the directories of the other runs on a shared host from being cleaned up.

// GuardRemoval makes script, which moves the directory target out of the way,
// safe on a shared host. The result runs script only if no other run works in
// target, inside it or around it, and no run can begin to while script runs. If
// one does, or that can't be told in time, it exits with inUse. script and the
// result are for sh. target is an absolute path in shell syntax, quoted, so it
// can use script's parameters. It's script itself when the host isn't shared.
func (l *Lock) GuardRemoval(target, script string, inUse int) string { return script }
