//go:build !windows

package lock

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// The short answers about who has a host, for every kind of lock.
func TestWhoHasTheHost(t *testing.T) {
	type answers struct {
		locked, held bool
		command      string // of GetLockInfo
	}
	const inA, inB = "test in /srv/rr/a", "test in /srv/rr/b"
	nobody := answers{}
	tests := []struct {
		name  string
		setup func(s sharing)
		want  answers
	}{
		{"nobody", func(sharing) {}, nobody},
		{"a run with the whole host", func(s sharing) { s.wholeLock(nil) },
			answers{true, true, "whole"}},
		{"a whole lock that isn't valid", func(s sharing) { s.write(s.inLock("info.json"), "not json {\n") },
			answers{true, true, ""}},
		{"a whole lock without an info.json", func(s sharing) { s.write(s.inLock("key.1"), "") },
			answers{true, true, ""}},
		{"a stale whole lock", func(s sharing) { s.goSilent(s.wholeLock(nil)) }, nobody},
		{"a run that ended", func(s sharing) { s.wholeLock(stopping) }, answers{locked: true}},
		{"runs that share it", func(s sharing) { s.joinSince("/srv/rr/a", time.Minute); s.joinSince("/srv/rr/b", time.Hour) },
			answers{true, true, inB}},
		{"runs that share it, the oldest one stale", func(s sharing) {
			s.joinSince("/srv/rr/a", time.Minute)
			s.goSilent(s.joinSince("/srv/rr/b", time.Hour))
		}, answers{true, true, inA}},
		{"only stale ones that share it", func(s sharing) { s.goSilent(s.join("/srv/rr/a", 4)) }, nobody},
		{"only one that shares it and ended", func(s sharing) { s.say(s.join("/srv/rr/a", 4), stopping) },
			answers{locked: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSharing(t, "/bin/sh")
			tt.setup(s)
			conn := connIn(repoDir)

			got := answers{locked: IsLocked(conn, s.cfg), held: IsHeld(conn, s.cfg)}
			if info := GetLockInfo(conn, s.cfg); info != nil {
				got.command = info.Command
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
