//go:build !windows

package cli

// These run `rr unlock` as a process against this machine's local host, like the
// tests of rr ps.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runsOn lists who has the host afterwards, as the pids rr ps gives.
func runsOn(t *testing.T) []float64 {
	t.Helper()
	hosts := psHostsJSON(t, runPsProcess(t, "ps").stdout)
	require.Len(t, hosts, 1)
	pids := []float64{}
	holders, _ := hosts[0]["holders"].([]any)
	for _, h := range holders {
		run, _ := h.(map[string]any)
		pid, _ := run["pid"].(float64)
		pids = append(pids, pid)
	}
	return pids
}

// startedAgo is the part of a holder's description that goes on with the clock.
var startedAgo = regexp.MustCompile(`started [0-9hms]+ ago`)

func TestUnlock_WhatItReleases(t *testing.T) {
	twoRuns := func(t *testing.T, lockBase string) {
		shareHost(t, lockBase, 4,
			slotHolder{pid: 42, dir: "/srv/rr/b", since: time.Minute, slots: []int{0, 2}},
			slotHolder{pid: 41, dir: "/srv/rr/a", since: 5 * time.Minute, slots: []int{1}})
	}
	oneRun := func(t *testing.T, lockBase string) {
		writeHolder(t, lockBase, `{"user":"sam","hostname":"desk","command":"bench","dir":"/srv/rr/a","pid":40}`)
	}
	const run41 = `{"user":"sam","hostname":"desk","command":"run 41","dir":"/srv/rr/a","held_slots":[1]}`
	const run42 = `{"user":"sam","hostname":"desk","command":"run 42","dir":"/srv/rr/b","held_slots":[0,2]}`
	const describes41 = "'run 41' held by sam@desk (pid 41, started X ago)"
	const describes42 = "'run 42' held by sam@desk (pid 42, started X ago)"

	tests := []struct {
		name   string
		setup  func(t *testing.T, lockBase string)
		args   []string
		want   string // data.hosts[0]
		pretty string
		left   []float64
	}{
		{
			name: "every run that shares the host", setup: twoRuns, args: []string{"dev"},
			want: `{"host":"dev","status":"released","holder":"` + describes41 + `","released":[` + run41 + `,` + run42 + `]}`,
			pretty: "◉ dev: lock released for 2 runs:\n" +
				"    slot 1: " + describes41 + "\n    slots 0, 2: " + describes42 + "\n",
			left: []float64{},
		},
		{
			name: "only the run with a slot", setup: twoRuns, args: []string{"dev", "--slot", "2"},
			want:   `{"host":"dev","status":"released","holder":"` + describes42 + `","released":[` + run42 + `]}`,
			pretty: "◉ dev: slots 0, 2 released (was held by " + describes42 + ")\n",
			left:   []float64{41},
		},
		{
			name: "a slot that no run has", setup: twoRuns, args: []string{"dev", "--slot", "3"},
			want:   `{"host":"dev","status":"not_locked","held_slots":[0,1,2]}`,
			pretty: "◇ dev: no run has slot 3 (in use: 0, 1, 2)\n",
			left:   []float64{41, 42},
		},
		{
			name: "a run with the whole host", setup: oneRun, args: []string{"dev"},
			want: `{"host":"dev","status":"released","holder":"'bench' held by sam@desk (pid 40)",
				"released":[{"user":"sam","hostname":"desk","command":"bench","dir":"/srv/rr/a","held_slots":[0]}]}`,
			pretty: "◉ dev: lock released (was held by 'bench' held by sam@desk (pid 40))\n",
			left:   []float64{},
		},
		{
			name: "slot 0 of a run with the whole host", setup: oneRun, args: []string{"dev", "--slot", "0"},
			want: `{"host":"dev","status":"released","holder":"'bench' held by sam@desk (pid 40)",
				"released":[{"user":"sam","hostname":"desk","command":"bench","dir":"/srv/rr/a","held_slots":[0]}]}`,
			pretty: "◉ dev: slot 0 released (was held by 'bench' held by sam@desk (pid 40))\n",
			left:   []float64{},
		},
		{
			name: "a lock that doesn't say whose it is", args: []string{"dev"},
			setup: func(t *testing.T, lockBase string) {
				require.NoError(t, os.MkdirAll(filepath.Join(lockBase, "rr.lock"), 0o755))
			},
			want:   `{"host":"dev","status":"released","holder":"unknown","released":[{"held_slots":[0]}]}`,
			pretty: "◉ dev: lock released\n",
			left:   []float64{},
		},
		{
			name: "a free host", setup: func(*testing.T, string) {}, args: []string{"dev", "--slot", "1"},
			want:   `{"host":"dev","status":"not_locked"}`,
			pretty: "◇ dev: no lock held\n",
			left:   []float64{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lockBase := slotsProject(t, 4)
			tt.setup(t, lockBase)
			got := runPsProcess(t, append([]string{"unlock"}, tt.args...)...)
			require.Equal(t, 0, got.code, got.stderr)
			assert.Empty(t, got.stderr)
			var envelope struct {
				Data struct {
					Hosts []json.RawMessage `json:"hosts"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal([]byte(startedAgo.ReplaceAllString(got.stdout, "started X ago")), &envelope), got.stdout)
			require.Len(t, envelope.Data.Hosts, 1)
			assert.JSONEq(t, tt.want, string(envelope.Data.Hosts[0]))
			assert.Equal(t, tt.left, runsOn(t))

			require.NoError(t, os.RemoveAll(lockBase))
			tt.setup(t, lockBase)
			pretty := runPsProcess(t, append([]string{"unlock", "--pretty"}, tt.args...)...)
			require.Equal(t, 0, pretty.code, pretty.stderr)
			assert.Equal(t, tt.pretty, startedAgo.ReplaceAllString(pretty.stdout, "started X ago"))
		})
	}
}

// A slot is one run's on one host, so rr has to know which.
func TestUnlock_SlotNeedsOneHost(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"all hosts", []string{"--all", "--slot", "1"}, "--slot and --all can't be used together"},
		{"several hosts and none named", []string{"--slot", "1"}, "--slot needs to know which host"},
		{"a slot below 0", []string{"dev", "--slot", "-1"}, "slots count from 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lockBase := slotsProject(t, 4)
			shareHost(t, lockBase, 4, slotHolder{pid: 41, dir: "/srv/rr/a", since: time.Minute, slots: []int{1}})
			got := runPsProcess(t, append([]string{"unlock"}, tt.args...)...)
			assert.Equal(t, 1, got.code)
			assert.Empty(t, got.stdout)
			assert.Equal(t, "CONFIG_INVALID", psErrorCode(t, got.stderr))
			assert.Contains(t, got.stderr, tt.want)
			assert.Equal(t, []float64{41}, runsOn(t))
		})
	}
}
