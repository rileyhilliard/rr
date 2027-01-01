package load

// One look at the host's load, shared by the commands that want it at the same
// time.

import (
	"context"
	"time"

	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// reading is a request for the host's load. Every command that waits for it is
// one of its users.
type reading struct {
	done   chan struct{} // closed once sample is there
	sample sample        // empty when the host didn't answer, or not in time
	users  int           // guarded by Sampler.mu
	cancel context.CancelFunc
}

// join returns the reading that's under way, or starts one that gets limit. It's
// nil when the last one still holds its session although nobody waits for it any
// more: a host that's stuck shouldn't get another. Call leave for what it
// returns.
func (s *Sampler) join(ctx context.Context, client sshutil.SSHClient, limit time.Duration) *reading {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != nil {
		if s.current.users == 0 {
			return nil
		}
		s.current.users++
		return s.current
	}
	// The command that starts a reading can end before the others that wait for it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	r := &reading{done: make(chan struct{}), users: 1, cancel: cancel}
	s.current = r
	go func() {
		defer cancel()
		got, err := read(ctx, client)
		if err == nil && ctx.Err() == nil {
			r.sample = got
		}
		s.mu.Lock()
		s.current = nil
		s.mu.Unlock()
		close(r.done)
	}()
	return r
}

// leave ends a command's interest in r. The last one to leave cuts it off.
func (s *Sampler) leave(r *reading) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.users--
	if r.users == 0 {
		r.cancel()
	}
}

// isReading reports whether a request is under way.
func (s *Sampler) isReading() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current != nil
}
