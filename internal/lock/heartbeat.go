package lock

// The heartbeat: how a run shows, while it runs, that it's still there.

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/util"
)

// heartbeatInterval is how often a holder touches its info.json. A var so
// tests can shorten it.
var heartbeatInterval = 30 * time.Second

// SetHeartbeatIntervalForTesting sets how often a holder touches its
// info.json and returns a func that restores the old value. Don't call it
// outside tests, or while a heartbeat is starting.
func SetHeartbeatIntervalForTesting(d time.Duration) func() {
	old := heartbeatInterval
	heartbeatInterval = d
	return func() { heartbeatInterval = old }
}

// StartHeartbeat spawns a goroutine that touches the info.json file every 30
// seconds to prove the lock holder is still alive. Stale detection uses the
// file's mtime, so regular touches keep the lock from being stolen. It goes on
// after failures: a host whose SSH sessions are all in use turns one away, and
// has room again later. Idempotent: no-op if already running.
func (l *Lock) StartHeartbeat() {
	if l == nil || l.conn == nil || l.conn.Client == nil {
		return
	}

	l.heartbeatMu.Lock()
	defer l.heartbeatMu.Unlock()

	if l.heartbeatStop != nil {
		return
	}

	stop := make(chan struct{})
	l.heartbeatStop = stop
	go l.heartbeat(stop, heartbeatInterval, answerLimit)
}

// heartbeat checks the lock once per tick. A stopped loop can still be
// waiting for a command when a new loop starts after Yield.
func (l *Lock) heartbeat(stop <-chan struct{}, interval, limit time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if err := l.touchInfo(stop, limit); err != nil {
				debugf("heartbeat touch failed: %v", err)
			}
		}
	}
}

// touchInfo is one heartbeat. It leaves another run's lock alone, or that would
// stay fresh after its holder died. That's not a reason to stop: a read that
// failed once looks the same.
//
// On a shared host it touches the lock's own info.json too, which an rr that
// doesn't know shared locks goes by. That's only for as long as this run is
// there, or a lock without live runs would stay fresh.
func (l *Lock) touchInfo(stop <-chan struct{}, limit time.Duration) error {
	dir, shared := l.place()
	answer, err := l.heartbeatCommand(stop, limit, readHolderCommand(dir, shared))
	if err != nil || answer.ExitCode != 0 {
		return err
	}
	holder, err := ParseLockInfo(answer.Stdout)
	if err != nil || !l.heartbeatHolder(stop, holder) {
		return err
	}

	// A delayed touch can reach the host after the lock changed hands.
	// Check the file again there. -c never creates it: an empty file would
	// keep the next holder from claiming its new lock dir.
	cmd := fmt.Sprintf(`f=%q; [ "$(cat "$f")" = %s ] && touch -c "$f"`, filepath.Join(dir, "info.json"),
		util.ShellQuote(strings.TrimRight(string(answer.Stdout), "\n")))
	if shared {
		cmd += fmt.Sprintf(` && [ ! -e %q ] && touch -c %q`, filepath.Join(dir, "retired"), filepath.Join(LockDir(l.cfg), "info.json"))
	}
	_, err = l.heartbeatCommand(stop, limit, cmd)
	return err
}

// heartbeatHolder applies a read only to the heartbeat that asked for it.
// A late answer mustn't mark a released or resumed lock lost, or warn.
func (l *Lock) heartbeatHolder(stop <-chan struct{}, holder *LockInfo) bool {
	l.infoMu.Lock()
	defer l.infoMu.Unlock()
	l.heartbeatMu.Lock()
	defer l.heartbeatMu.Unlock()
	if l.released || l.heartbeatStop != stop {
		return false
	}
	if l.Info == nil || !sameHolder(l.Info, holder) {
		l.setLost(holder)
		return false
	}
	return true
}

// heartbeatCommand waits without infoMu, so updates and Release can go on.
// Await leaves the user's command on this connection running. A timeout
// leaves Exec running too, so only Exec itself can clear heartbeatBusy.
func (l *Lock) heartbeatCommand(stop <-chan struct{}, limit time.Duration, cmd string) (host.Answer, error) {
	l.heartbeatMu.Lock()
	if l.heartbeatStop != stop || l.heartbeatBusy {
		l.heartbeatMu.Unlock()
		return host.Answer{ExitCode: -1}, nil
	}
	l.heartbeatBusy = true
	client := l.conn.Client
	l.heartbeatMu.Unlock()

	return host.Await(context.Background(), limit, func() (host.Answer, error) {
		stdout, stderr, code, err := client.Exec(cmd)
		l.heartbeatMu.Lock()
		l.heartbeatBusy = false
		l.heartbeatMu.Unlock()
		return host.Answer{Stdout: stdout, Stderr: stderr, ExitCode: code}, err
	})
}

// StopHeartbeat stops the heartbeat without waiting for the host. Idempotent
// and safe for concurrent calls.
func (l *Lock) StopHeartbeat() {
	if l == nil {
		return
	}
	l.heartbeatMu.Lock()
	defer l.heartbeatMu.Unlock()
	if l.heartbeatStop != nil {
		close(l.heartbeatStop)
		l.heartbeatStop = nil
	}
}
