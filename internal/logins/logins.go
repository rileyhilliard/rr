package logins

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/filelock"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// Default is shared by all dials and looks in one rr process.
var Default = &Limiter{}

// Limiter uses the user's login history. Tests can supply a clock.
type Limiter struct {
	Now     func() time.Time
	Wait    func(context.Context, time.Duration) error
	Notice  func(alias, message string)
	warned  sync.Once
	waiting sync.Map
}

const (
	recheck        = 10 * time.Millisecond  // a transaction takes no longer than this
	pendingRecheck = 250 * time.Millisecond // a login in progress takes about this long
)

func (l *Limiter) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func wait(ctx context.Context, duration time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(duration):
		return nil
	}
}

func (l *Limiter) warn(err error) {
	if l.Notice != nil {
		l.warned.Do(func() {
			l.Notice("", fmt.Sprintf("Can't record SSH logins (%v). Continuing without limits. Check that ~/.rr/logins or the temporary directory is writable.", err))
		})
	}
}

// Try the private temp directory when a sandbox won't allow ~/.rr.
func (l *Limiter) update(ctx context.Context, fn func(store, time.Time) error) error {
	change := func(s store) error {
		now := l.now()
		if err := s.prune(now); err != nil {
			return err
		}
		return fn(s, now)
	}
	if home, err := os.UserHomeDir(); err == nil {
		err = transaction(ctx, filepath.Join(home, ".rr", "logins"), change)
		if err == nil || ctx.Err() != nil {
			return err
		}
	}
	dir := filepath.Join(os.TempDir(), fmt.Sprintf("rr-logins-%d", os.Getuid()))
	return transaction(ctx, dir, change)
}

// Move future times back on disk too, or every retry would restart the wait.
func (s store) prune(now time.Time) error {
	for k, records := range s.records {
		var covered time.Time
		for _, r := range records {
			if r.kind == asking && r.prior > 0 && now.Sub(r.at) >= answerGrace {
				covered = later(covered, r.at)
			}
		}
		kept := records[:0]
		for _, r := range records {
			if !r.reserved() && r.at.After(now) {
				old := r
				r.at = now
				if err := s.replace(old, r); err != nil {
					return err
				}
			}
			// A streak of misses survives the minute until a command answers.
			if !r.reserved() && now.Sub(r.at) >= window && (r.kind != asking || r.at.Before(covered)) {
				if err := s.remove(r); err != nil {
					return err
				}
				continue
			}
			kept = append(kept, r)
		}
		s.records[k] = kept
	}
	return nil
}

// Look admits all entries or none, so a refused call can't keep a host
// over its limit. Give the longest delay when several are over.
func (l *Limiter) Look(command LookCommand, aliases []string) LookLimit {
	if l == nil || len(aliases) == 0 {
		return LookLimit{}
	}
	var limit LookLimit
	err := l.update(context.Background(), func(s store, now time.Time) error {
		for _, alias := range aliases {
			if hit := checkLooks(s.records[key(alias)], now); hit.RetryAfter > limit.RetryAfter {
				limit = hit
				limit.Alias = alias
			}
		}
		if limit.Total != 0 {
			return nil
		}
		for _, alias := range aliases {
			_, f, err := s.add(alias, string(command), now)
			if err != nil {
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		l.warn(err)
		return LookLimit{}
	}
	return limit
}

// Turn holds a place while authentication is in progress. Finish must be
// called on both success and failure.
type Turn struct {
	limiter *Limiter
	dir     string
	file    *os.File
	record  record
	probe   bool
}

// Before waits for a login slot, or refuses a host that isn't answering.
func (l *Limiter) Before(ctx context.Context, alias string, probe bool) (*Turn, error) {
	if l == nil {
		return nil, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var d decision
		var turn *Turn
		err := l.update(ctx, func(s store, now time.Time) error {
			d = mayLogIn(s.records[key(alias)], now, probe)
			if d.missed != 0 || d.wait > 0 {
				return nil
			}
			var err error
			turn, err = l.reserve(s, alias, now, probe)
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			l.warn(err)
			return nil, nil
		}
		if d.missed != 0 {
			return nil, d.refusal(alias)
		}
		if turn != nil {
			return turn, nil
		}
		if err := l.waitForTurn(ctx, alias, d); err != nil {
			return nil, err
		}
	}
}

func (l *Limiter) reserve(s store, alias string, now time.Time, probe bool) (*Turn, error) {
	kind := dialing
	if probe {
		kind = probing
	}
	r, f, err := s.add(alias, kind, now)
	if err != nil {
		return nil, err
	}
	ok, err := filelock.TryLock(f)
	if !ok {
		_ = f.Close() // the next transaction discards the unlocked reservation
		if err == nil {
			err = fmt.Errorf("couldn't reserve a login for %s", alias)
		}
		return nil, err
	}
	return &Turn{l, s.dir, f, r, probe}, nil
}

func (l *Limiter) waitForTurn(ctx context.Context, alias string, d decision) error {
	if l.Notice != nil {
		if _, sent := l.waiting.LoadOrStore(alias, true); !sent {
			l.Notice(alias, d.waitNotice(alias)+" To run several commands on a host, join them in one 'rr run', which logs in once.")
		}
	}
	if l.Wait != nil {
		return l.Wait(ctx, d.wait)
	}
	return wait(ctx, d.wait)
}

func (d decision) waitNotice(alias string) string {
	if d.count >= burst {
		return fmt.Sprintf("Waiting %s before logging in to %s: rr has logged in %d times in the last minute.", seconds(d.wait), alias, d.count)
	}
	return fmt.Sprintf("Waiting for other rr commands to log in to %s: %d are doing so now, and rr has logged in %d times in the last minute.", alias, d.pending, d.count)
}

func seconds(d time.Duration) time.Duration {
	return (d + time.Second - 1).Truncate(time.Second)
}

func (d decision) refusal(alias string) error {
	next := fmt.Sprintf("rr tries it again in %s.", seconds(d.wait))
	if d.retrying {
		next = "Another rr is trying it now."
	}
	return errors.WrapWithCode(sshutil.ErrNoAnswer, errors.ErrSSH,
		fmt.Sprintf("'%s' didn't answer the last %d times rr logged in, most recently %s ago. %s", alias, d.missed, d.age.Truncate(time.Second), next),
		"Use another host until then.")
}

// Finish replaces the reservation with a login only after authentication.
// The file lock stays held until the directory lock protects the rename.
func (t *Turn) Finish(connected bool) {
	if t == nil {
		return
	}
	defer func() {
		if t.file != nil {
			_ = t.file.Close() // directory gone, still release the reservation
		}
	}()
	err := transaction(context.Background(), t.dir, func(s store) error {
		if err := t.file.Close(); err != nil {
			return err
		}
		t.file = nil
		if !connected {
			return s.remove(t.record)
		}
		before := t.record
		t.record.at = t.limiter.now()
		t.record.kind = asking
		if t.probe {
			t.record.kind = login
		} else if h := summarize(s.records[t.record.key], t.record.at); h.missed >= missedLimit && !h.fresh {
			t.record.prior = h.missed
		}
		return s.replace(before, t.record)
	})
	if err != nil {
		t.limiter.warn(err)
	}
}

// Answered clears every miss up to the answer, including on other connections.
// All the logins still count toward the pace.
func (t *Turn) Answered() {
	if t == nil {
		return
	}
	err := transaction(context.Background(), t.dir, func(s store) error {
		for _, r := range s.records[t.record.key] {
			if r.kind == asking {
				done := r
				done.kind, done.prior = login, 0
				if err := s.replace(r, done); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.limiter.warn(err)
	}
}

// Closed removes a login when rr stopped before it gave the host a chance.
func (t *Turn) Closed() {
	if t == nil || t.limiter.now().Sub(t.record.at) >= answerGrace {
		return
	}
	err := transaction(context.Background(), t.dir, func(s store) error {
		for _, r := range s.records[t.record.key] {
			if r.id == t.record.id && r.kind == asking {
				return s.remove(r)
			}
		}
		return nil
	})
	if err != nil {
		t.limiter.warn(err)
	}
}
