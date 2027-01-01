//go:build !windows

package lock

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The short answers about who has a host, for every kind of lock.
func TestWhoHasTheHost(t *testing.T) {
	type answers struct {
		locked, held bool
		command      string // of GetLockInfo
		holder       string // of GetLockHolder, "@" for this process
		found        bool
		describes    string // what Find's holder has in it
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
			answers{true, true, "whole", "sam@desk.invalid (pid 41)", true, "'whole' held by sam@desk.invalid (pid 41"}},
		{"a whole lock that isn't valid", func(s sharing) { s.write(s.inLock("info.json"), "not json {\n") },
			answers{true, true, "", "not json {", true, "not json {"}},
		{"a whole lock without an info.json", func(s sharing) { s.write(s.inLock("key.1"), "") },
			answers{true, true, "", "unknown", true, "unknown"}},
		{"a stale whole lock", func(s sharing) { s.goSilent(s.wholeLock(nil)) },
			answers{found: true, describes: "'whole' held by"}},
		{"a run that ended", func(s sharing) { s.wholeLock(stopping) },
			answers{locked: true, found: true, describes: "'whole' held by"}},
		{"runs that share it", func(s sharing) { s.joinSince("/srv/rr/a", time.Minute); s.joinSince("/srv/rr/b", time.Hour) },
			answers{true, true, inB, "@", true, "'" + inB + "' held by"}},
		{"runs that share it, the oldest one stale", func(s sharing) {
			s.joinSince("/srv/rr/a", time.Minute)
			s.goSilent(s.joinSince("/srv/rr/b", time.Hour))
		}, answers{true, true, inA, "@", true, "'" + inB + "' held by"}},
		{"only stale ones that share it", func(s sharing) { s.goSilent(s.join("/srv/rr/a", 4)) },
			answers{found: true, describes: "'" + inA + "' held by"}},
		{"only one that shares it and ended", func(s sharing) { s.say(s.join("/srv/rr/a", 4), stopping) },
			answers{locked: true, found: true, describes: "'" + inA + "' held by"}},
	}
	self, err := NewLockInfo("")
	require.NoError(t, err)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSharing(t, "/bin/sh")
			tt.setup(s)
			conn := connIn(repoDir)

			got := answers{locked: IsLocked(conn, s.cfg), held: IsHeld(conn, s.cfg), holder: GetLockHolder(conn, s.cfg)}
			if info := GetLockInfo(conn, s.cfg); info != nil {
				got.command = info.Command
			}
			if got.holder == self.String() {
				got.holder = "@"
			}
			describes, found, err := Find(conn, s.cfg)
			require.NoError(t, err)
			got.found = found
			assert.Contains(t, describes, tt.want.describes)
			if tt.want.describes == "" {
				assert.Empty(t, describes)
			}
			got.describes = tt.want.describes
			assert.Equal(t, tt.want, got)
		})
	}
}
