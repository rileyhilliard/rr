package logins

// The line of rr commands that wait to log in to an entry.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// A waiting rr checks at least every 3 seconds. One that hasn't for this long is
// suspended, so the others go past it.
const suspendedAfter = 10 * time.Second

// place is a caller's place in line. Its record's time is its rank. A nil place
// is that of a caller who hasn't had to wait yet.
type place struct {
	file   *os.File // locked while the caller waits
	record record
}

// ahead counts who goes before line: everyone, for a caller without a place.
func ahead(records []record, line *place, now time.Time) int {
	n := 0
	for _, r := range records {
		if r.kind != waiting || now.Sub(r.checked).Abs() >= suspendedAfter {
			continue
		}
		if line == nil || r.at.Before(line.record.at) {
			n++
		}
	}
	return n
}

// keepPlace shows that the caller is still waiting. It puts a caller without a
// place at the end of the line, also when the clock says it came earlier.
func (s store) keepPlace(line *place, alias string, now time.Time) (*place, error) {
	if line == nil {
		at := now
		for _, r := range s.records[key(alias)] {
			if r.kind == waiting && !r.at.Before(at) {
				at = r.at.Add(1)
			}
		}
		r, f, err := s.hold(alias, waiting, at)
		if err != nil {
			return nil, err
		}
		line = &place{f, r}
	}
	return line, os.Chtimes(filepath.Join(s.dir, line.record.name()), now, now)
}

// leave lets the others move up. An unlocked place doesn't count, and the next
// transaction removes its file.
func (line *place) leave() {
	if line != nil {
		_ = line.file.Close() // nothing was written to it
	}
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

// waitNotice says how long the wait is when the pace decides it. Until the burst
// is spent it depends on how fast others log in, which rr can't know.
func (d decision) waitNotice(alias string) string {
	history := fmt.Sprintf("rr has logged in %d times in the last minute.", d.count)
	others := fmt.Sprintf("%d other rr commands go first", d.first)
	if d.first == 1 {
		others = "1 other rr command goes first"
	}
	switch {
	case d.first == 0:
		return fmt.Sprintf("Waiting %s before logging in to %s: %s", seconds(d.due), alias, history)
	case d.due > 0:
		return fmt.Sprintf("Waiting about %s before logging in to %s: %s, and %s", seconds(d.due), alias, others, history)
	default:
		return fmt.Sprintf("Waiting to log in to %s: %s, and %s", alias, others, history)
	}
}
