// Package logins limits how often rr on this machine logs in to an SSH entry.
package logins

import "time"

const (
	// A burst covers a normal series of commands, including status's probes.
	burst  = 20
	window = time.Minute
	// A host gets a burst for each of its slots, but no more than this many: it
	// still runs its login scripts for every login.
	maxShares = 5
	// A host may need a few seconds to start its first shell.
	answerGrace = 5 * time.Second
	// One lost connection may be a fluke. After two, give the host a rest.
	missedLimit = 2
	pause       = 30 * time.Second
)

// pace is how often a host may be logged in to.
type pace struct {
	burst   int           // logins a minute that don't wait
	spacing time.Duration // between logins once the burst is spent
}

// paceFor spreads the same allowance over a minute once the burst is spent.
func paceFor(slots int) pace {
	logins := burst * min(max(slots, 1), maxShares)
	return pace{burst: logins, spacing: window / time.Duration(logins)}
}

type record struct {
	key, id string
	kind    string // a look's command, or one of the kinds below
	at      time.Time
	prior   int // earlier misses covered by this retry once it, too, goes unanswered
	// checked is when a waiting rr last looked whether it may go. It's the
	// file's modification time.
	checked time.Time
}

const (
	dialing = "dialing" // reserves a turn but isn't a login
	probing = "probing" // the same, for a login that won't run a command
	login   = "login"   // a probe or a login that got an answer
	asking  = "asking"  // logged in and expecting a command to answer
	waiting = "waiting" // a place in line, which an older rr doesn't know and leaves alone
)

// LookCommand is a command that only looks at hosts. Its value is what the
// user types, and the kind of its records.
type LookCommand string

const (
	Ps          LookCommand = "rr ps"
	Status      LookCommand = "rr status"
	MonitorOnce LookCommand = "rr monitor --once"
)

func (r record) look() bool {
	switch LookCommand(r.kind) {
	case Ps, Status, MonitorOnce:
		return true
	}
	return false
}

// LookLimit describes the busiest command and when another look is due.
type LookLimit struct {
	Alias, Command string
	Total, Count   int
	RetryAfter     time.Duration
}

func checkLooks(records []record, now time.Time) LookLimit {
	var limit LookLimit
	counts := make(map[string]int)
	for _, r := range records {
		if !r.look() {
			continue
		}
		left := window - max(0, now.Sub(r.at))
		if left <= 0 {
			continue
		}
		limit.Total++
		counts[r.kind]++
		if counts[r.kind] > limit.Count || counts[r.kind] == limit.Count && r.kind < limit.Command {
			limit.Command, limit.Count = r.kind, counts[r.kind]
		}
		if limit.RetryAfter == 0 || left < limit.RetryAfter {
			limit.RetryAfter = left
		}
	}
	if limit.Total < burst {
		return LookLimit{}
	}
	return limit
}

type decision struct {
	wait     time.Duration // until the next look at the records
	due      time.Duration // about how long until the login, 0 if rr can't tell
	first    int           // logins that go before this one
	count    int
	missed   int
	age      time.Duration
	retrying bool
}

type history struct {
	count, missed       int
	dials, probes       int // logins in progress
	lastLogin, lastMiss time.Time
	lastProbe           time.Time
	fresh               bool
}

// A retry includes the count from before the pause. Once the retry itself
// goes unanswered we can discard old logins without forgetting the streak.
func summarize(records []record, now time.Time) history {
	var h history
	var streak int
	for _, r := range records {
		switch r.kind {
		case dialing:
			h.dials++
			continue
		case probing:
			h.probes++
			continue
		case asking:
			if now.Sub(r.at) >= answerGrace {
				h.missed++
				h.lastMiss = later(h.lastMiss, r.at)
				streak = max(streak, r.prior+1)
			} else {
				h.fresh = true
			}
		case login:
			// An answer clears the misses, so a login after a miss was a probe.
			h.lastProbe = later(h.lastProbe, r.at)
		default:
			continue // a place in line, or a look, which may not have reached the host
		}
		if now.Sub(r.at) < window {
			h.count++
			h.lastLogin = later(h.lastLogin, r.at)
		}
	}
	h.missed = max(h.missed, streak)
	return h
}

// A new login doesn't count as a miss for five seconds. During a recovery
// attempt those seconds still belong to the one rr trying the host. ahead is how
// many others have waited longer.
func mayLogIn(records []record, now time.Time, probe bool, p pace, ahead int) decision {
	h := summarize(records, now)
	d := decision{count: h.count}
	if h.missed >= missedLimit {
		d.age = now.Sub(h.lastMiss)
		d.retrying = h.fresh || h.dials > 0
		d.wait = max(0, pause-d.age)
		if probe {
			// A probe can't tell whether commands work again, so it neither
			// ends the pause nor uses up a command's turn. It has its own.
			d.retrying = d.retrying || h.probes > 0
			d.wait = max(d.wait, pause-now.Sub(h.lastProbe))
		}
		if d.wait > 0 || d.retrying {
			d.missed = h.missed
			return d
		}
	}
	pending := h.dials + h.probes
	d.first = ahead + pending
	if h.count >= p.burst {
		d.wait = max(0, p.spacing-max(0, now.Sub(h.lastLogin)))
		d.due = d.wait + time.Duration(d.first)*p.spacing
	}
	if d.wait == 0 && (ahead > 0 || pending > 0 && h.count+pending >= p.burst) {
		// A pending signature may still fail. Recheck without charging it.
		d.wait = pendingRecheck
	}
	return d
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
