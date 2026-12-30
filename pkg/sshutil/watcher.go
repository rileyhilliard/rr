package sshutil

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/logger"
	"golang.org/x/crypto/ssh"
)

// sshd leaves a command without a PTY running when its connection goes away,
// and a dead rr can't stop it. So while commands run, their connection has one
// more session, with a watcher in it: a small script that's told which shells
// are running and stops them when its input ends while some still are. It's one
// per connection rather than per command because sshd's MaxSessions (10 by
// default) counts it, and parallel dependencies share a connection.
//
// The watcher only knows a shell once its pid has gone to rr and back, and its
// own session takes a while to start. Until then a guard stands in for it: a
// background process that starts along with the command (see pidReporter.wrap).

var watchLog = logger.NewEnvLogger("[ssh]")

// watchCommand is the watcher. Each line of its input lists the login shells
// of the commands running now, and replaces the line before. Once the input
// ends, it sends the process groups of the shells on the last line, and of
// everything running under them, SIGTERM and then SIGKILL. A shell that's gone
// by then finished its command, so what it left in the background stays.
//
// The host's login shell parses this, whichever it is, so the scripts are one
// line each and have no single quote, backslash or exclamation mark.
//
// jobs is where the connection's commands are on record (see jobs.go), "" for
// nowhere.
func watchCommand(jobs string) string {
	return fmt.Sprintf("sh -c '%s' rr-watcher '%s' %q", oneLine(watchScript), oneLine(watchedTargets), jobs)
}

// watchScript takes watchedTargets as $1 and where the jobs are on record as $2.
const watchScript = `
exec >/dev/null 2>&1;
jobs=$2;
` + stopFunction + endGuardFunction + `
running=;
while read -r line; do
	case $line in
	guard*) end_guard ${line#guard};;
	*) running=$line; since=$(date +%s);;
	esac;
done;
[ "$running" ] || exit 0;
stop "$running" $(( $(date +%s) - since ))`

// stopFunction defines stop, which stops the commands of the login shells $1,
// last heard of $2 seconds ago. When ps or awk doesn't work (some builds of
// busybox have no etime), it's left with each shell and the group it leads, if
// the SSH server made it a leader: OpenSSH does, Dropbear doesn't.
//
// If the commands are on record in $jobs, it notes there which shells it tells
// to stop. Whoever wants the host next then waits for what's left of those.
const stopFunction = guardMark + `$1;
stop() {
	targets=$(ps -A -o ppid= -o pid= -o pgid= -o etime= | awk -v running="$1" -v silent="$2" "$pick") ||
		targets=$(for shell in $1; do kill -0 "$shell" && echo "-$shell $shell"; done);
	[ "$targets" ] || exit 0;
	[ "$jobs" ] && for shell in $1; do kill -0 "$shell" && echo > "$jobs/stopped.$shell"; done;
	for target in $targets; do kill -TERM $target; done;
	sleep 3;
	for target in $targets; do kill -KILL $target; done;
};`

// watchedTargets is the awk program that picks what to signal out of ps's
// list: process groups, as -pgid, or single processes where the group isn't the
// shell's own (Dropbear runs a whole connection in one). The groups the shells
// lead come last, because a guard that kills its own can't go on. It skips a shell
// younger than the last line of input, which listed it: sshd can take hours to
// notice a dead connection, and by then another process may have the pid. The
// minute allowed on top is for a host clock that was set forward meanwhile.
// etime is [[dd-]hh:]mm:ss. It fails when ps listed nothing.
const watchedTargets = `
{
	children[$1] = children[$1] " " $2;
	group[$2] = $3;
	n = split($4, t, /[-:]/);
	age[$2] = ((t[n-3] * 24 + t[n-2]) * 60 + t[n-1]) * 60 + t[n];
}
END {
	shells = count = split(running, queue);
	for (i = 1; i <= count; i++) {
		pid = queue[i];
		if (i <= shells) {
			if (age[pid] + 60 < silent) continue;
			if ((pid in group) == 0) continue;
			if (group[pid] == pid) own[pid] = 1;
			else shared[group[pid]] = 1;
		}
		if (group[pid] in shared) targets = targets " " pid;
		else if (group[pid] > 1 && (group[pid] in own) == 0) targets = targets " -" group[pid];
		n = split(children[pid], found);
		for (j = 1; j <= n; j++) queue[++count] = found[j];
	}
	for (leader in own) targets = targets " -" leader;
	print targets;
	exit (NR == 0);
}`

// guardScript starts the guard of the login shell it runs under, and leaves its
// pid in $!. It comes after stopFunction, with $jobs set. The guard looks once a second
// whether that shell still has the same parent, the sshd process of this
// connection. Once it hasn't, sshd is gone, and the guard stops the command like
// the watcher does. It ends with the shell, when the watcher takes over, or
// after a minute: by then the watcher is up, or the host has no session for it.
//
// It asks ps for the parent rather than sending sshd a signal 0, which fails
// just as well when sshd runs as root. It lists every process because busybox's
// ps has no -p. With no answer, or a parent that's pid 1 from the start, it
// can't tell and gives up. It ignores SIGTERM because it's in the group it stops.
var guardScript = fmt.Sprintf(`
parent() {
	ps -A -o pid= -o ppid= 2>/dev/null | while read -r pid ppid; do [ $pid = $PPID ] && echo $ppid; done;
};
sshd=$(parent);
{
	trap "" TERM;
	[ $sshd -gt 1 ] || exit;
	left=%d;
	while now=$(parent); [ $now = $sshd ]; do
		left=$((left - 1));
		[ $left -gt 0 ] && sleep 1 || exit;
	done;
	[ $now ] && stop $PPID 0;
} </dev/null >/dev/null 2>&1 &`, guardChecks)

// guardChecks is how often a guard looks, once a second, before it ends.
const guardChecks = 60

// guardMark is what a guard's script starts with, for end_guard to know it by. A
// ps that cuts long arguments short still shows it.
const guardMark = "pick="

// endGuardFunction defines end_guard, which ends the guard with the pid $1. The
// guard can have ended by itself and the pid be another process's by now, so
// that has to be running the guard's script.
const endGuardFunction = `
end_guard() {
	ps -A -o pid= -o args= | while read -r pid args; do
		case "$pid $args" in "$1 "*` + guardMark + `*) kill -KILL $1;; esac;
	done;
};`

func oneLine(script string) string {
	return strings.Join(strings.Fields(script), " ")
}

// watchers has the current watcher of each connection that's running a command
// (*ssh.Client to *watcher).
var watchers sync.Map

// watcher is rr's end of the watcher on a host. It lasts from a connection's
// first command until none is left running, and is best effort: without it
// commands run all the same.
type watcher struct {
	previous <-chan struct{} // the ended of the one before it; nil if none
	ended    chan struct{}   // closed once the host has its session back

	mu      sync.Mutex
	shells  []int
	guards  map[int]int    // by shell, the ones the host's watcher hasn't ended yet
	session *ssh.Session   // nil until the host has started it
	stdin   io.WriteCloser // the session's
	closed  bool           // takes no more shells
}

// watchShell puts shell on the list of its connection's watcher, starting one
// if there's none. The watcher then takes over from guard, which is 0 when the
// shell has none. It doesn't wait for the host.
func (c *Client) watchShell(shell, guard int) *watcher {
	for {
		next := &watcher{ended: make(chan struct{})}
		current, found := watchers.LoadOrStore(c.Client, next)
		if !found {
			go next.run(c)
		}
		w := current.(*watcher)
		if w.add(shell, guard) {
			return w
		}
		next.previous = w.ended
		if watchers.CompareAndSwap(c.Client, w, next) {
			go next.run(c)
		}
	}
}

// run keeps the watcher's session open until the watcher exits or the
// connection drops. It first waits for the one before it to end, so that a
// connection never has two.
func (w *watcher) run(c *Client) {
	defer w.end(c)
	if w.previous != nil {
		<-w.previous
	}
	if w.isClosed() {
		return // its commands finished while it waited
	}
	err := w.serve(c)
	if IsConnectionLost(err) {
		w.close() // the host is stopping what's on the list
		return
	}
	w.giveUp(c.Host, err)
}

// end makes room for the connection's next watcher.
func (w *watcher) end(c *Client) {
	watchers.CompareAndDelete(c.Client, w)
	close(w.ended)
}

// giveUp ends the watcher early, because of reason.
func (w *watcher) giveUp(host string, reason error) {
	if left := w.close(); left > 0 {
		watchLog.Debug("nothing on %s will stop %d running command(s) if rr dies: %v", host, left, reason)
	}
}

func (w *watcher) serve(c *Client) error {
	session, err := c.newSSHSession()
	if err != nil {
		return fmt.Errorf("couldn't open a session for the watcher: %w", err)
	}
	defer session.Close()
	stdin, err := session.StdinPipe()
	if err != nil {
		return fmt.Errorf("couldn't open the watcher's input: %w", err)
	}
	if err := session.Start(watchCommand(c.jobs.path())); err != nil {
		return fmt.Errorf("couldn't start the watcher: %w", err)
	}
	w.attach(session, stdin)
	if err := session.Wait(); err != nil {
		return fmt.Errorf("the watcher ended: %w", err)
	}
	return nil
}

// attach sends the list as it is by now to the watcher that just started.
func (w *watcher) attach(session *ssh.Session, stdin io.WriteCloser) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.session, w.stdin = session, stdin
	w.send()
}

func (w *watcher) isClosed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

// add reports false when the watcher takes no more shells.
func (w *watcher) add(shell, guard int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return false
	}
	w.shells = append(w.shells, shell)
	if guard > 1 {
		if w.guards == nil {
			w.guards = map[int]int{}
		}
		w.guards[shell] = guard
	}
	w.send()
	return true
}

// remove takes a command's shell off the list, and ends the watcher with the
// last one. The shell's guard ends by itself, and later its pid can be another
// process's, so that's forgotten too.
func (w *watcher) remove(shell int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	delete(w.guards, shell)
	w.shells = slices.DeleteFunc(w.shells, func(s int) bool { return s == shell })
	w.closed = len(w.shells) == 0
	w.send()
}

// close ends the watcher without stopping what's on its list, and returns how
// many commands that leaves unwatched.
func (w *watcher) close() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	left := len(w.shells)
	w.shells = nil
	w.closed = true
	w.send()
	return left
}

// send writes the list, then the guards it makes unnecessary, and ends a closed
// watcher, whose list is empty. The SIGKILL is for one that isn't reading yet,
// because the login shell that starts it is slow; a host that ignores it gets
// the end of the input. All of this only fails when the connection or the
// watcher is gone, which run reports.
func (w *watcher) send() {
	if w.session == nil {
		return
	}
	_, _ = fmt.Fprintln(w.stdin, strings.Trim(fmt.Sprint(w.shells), "[]"))
	for _, guard := range w.guards {
		_, _ = fmt.Fprintf(w.stdin, "guard%d\n", guard)
	}
	w.guards = nil // once each, for the same reason as in remove
	if w.closed {
		_ = w.stdin.Close()
		_ = w.session.Signal(ssh.SIGKILL)
	}
}

// sessionOpenLimit is how long a host gets to open a session, including a
// retry after a refusal. A var so tests can shorten it.
var sessionOpenLimit = 15 * time.Second

// openSession waits up to sessionOpenLimit for a command's session. SSH can't
// cancel an open without closing the connection other commands are using.
func (c *Client) openSession(ctx context.Context) (*ssh.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("opening SSH session: %w", err)
	}
	openCtx, cancel := context.WithTimeout(ctx, sessionOpenLimit)
	defer cancel()

	type result struct {
		session *ssh.Session
		err     error
	}
	// Only hand the session over if the caller is still waiting for it.
	opened := make(chan result)
	go func() {
		session, err := c.openWithRetry(openCtx)
		if openCtx.Err() == nil {
			select {
			case opened <- result{session, err}:
				return
			case <-openCtx.Done():
			}
		}
		if session != nil {
			if err := session.Close(); err != nil {
				watchLog.Debug("couldn't close a late session on %s: %v", c.Host, err)
			}
		}
	}()

	select {
	case r := <-opened:
		return r.session, r.err
	case <-openCtx.Done():
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("opening SSH session: %w", err)
		}
		return nil, fmt.Errorf("opening SSH session: %w", ErrNoAnswer)
	}
}

// openWithRetry takes back the watcher's session if the host refuses one
// more. Until the retry finishes it stands in for the connection's watcher,
// so that a new one can't take the session first.
func (c *Client) openWithRetry(ctx context.Context) (*ssh.Session, error) {
	session, err := c.newSSHSession()
	var refused *ssh.OpenChannelError
	if !stderrors.As(err, &refused) || ctx.Err() != nil {
		return session, err
	}
	standIn := &watcher{closed: true, ended: make(chan struct{})}
	previous, found := watchers.Swap(c.Client, standIn)
	defer standIn.end(c)
	if found {
		w := previous.(*watcher)
		w.giveUp(c.Host, fmt.Errorf("the host allows no more sessions: %w", err))
		select {
		case <-w.ended:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	// sshd frees the session only after it has handled everything it received
	// along with the close, so wait for an answer before asking again.
	if _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); err != nil {
		return nil, fmt.Errorf("waiting to retry the session open: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.newSSHSession()
}

// watchedCommand is one command's place with the watcher.
type watchedCommand struct {
	client *Client

	mu      sync.Mutex
	shell   int
	guard   int
	watcher *watcher // nil until the command's shell has said its pid
	over    bool
}

// started has the command watched from now on. shell and guard are 0 when
// they're unknown.
func (w *watchedCommand) started(shell, guard int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.over || shell <= 1 {
		return
	}
	w.shell, w.guard = shell, guard
	w.watcher = w.client.watchShell(shell, guard)
}

// leave ends the watching of a command that was canceled and is still cleaning
// up, so that it can finish after rr has exited. The watcher may never have been
// up to end the command's guard, so this does.
func (w *watchedCommand) leave() {
	w.end()
	w.mu.Lock()
	guard := w.guard
	w.mu.Unlock()
	if guard > 1 {
		w.client.execWithin(interruptGrace, fmt.Sprintf(`sh -c '%s end_guard %d' 2>/dev/null`, oneLine(endGuardFunction), guard))
	}
}

// end stops watching the command, whether or not it's still running. A shell
// that says its pid after this isn't watched.
func (w *watchedCommand) end() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.over = true
	if w.watcher != nil {
		w.watcher.remove(w.shell)
	}
}
