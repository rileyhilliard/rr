package load

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadSummary(t *testing.T) {
	const cores = "\ncpu0 1 0 0 1\ncpu1 1 0 0 1\n"
	const mem = "MemTotal: 100 kB\nMemFree: 20 kB\nCached: 10 kB\n"
	const top = "CPU usage: 99% user, 0% sys, 1% idle\nCPU usage: "
	const vm = "Pages active: 10.\nPages wired down: 2.\nhw.memsize: 393216\n"
	start := time.Unix(0, 0)
	for _, tc := range []struct {
		name    string
		points  []sample
		seconds []int
		end     int
		gaps    int
		want    string
	}{
		{
			// One busy interval, then a missed tick and two idle intervals.
			"linux", []sample{
				linux("cpu 100 0 0 100"+cores, mem),
				linux("cpu 200 0 0 100"+cores, mem),
				linux("cpu 200 0 0 300"+cores, mem),
				linux("cpu 200 0 0 400"+cores, mem),
			}, []int{5, 10, 20, 25}, 30, 1,
			`{"cores":2,"cpu_avg_pct":25,"cpu_peak_pct":100,"cpu_last_20s_pct":0,"mem_peak_pct":70,"samples":4,"gaps":1}`,
		},
		{
			"darwin", []sample{
				darwin(top+"80% user, 0% sys, 20% idle", vm, "4"),
				darwin(top+"25% user, 0% sys, 75% idle", vm, "4"),
			}, []int{5, 10}, 25, 0,
			`{"cores":4,"cpu_avg_pct":52.5,"cpu_peak_pct":80,"cpu_last_20s_pct":25,"mem_peak_pct":50,"samples":2}`,
		},
		{
			"shorter than 25s", []sample{
				linux("cpu 10 0 0 10"+cores, mem),
				linux("cpu 11 0 0 12"+cores, mem),
			}, []int{5, 10}, 24, 0,
			`{"cores":2,"cpu_avg_pct":33.3,"cpu_peak_pct":33.3,"mem_peak_pct":70,"samples":2}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i, sec := range tc.seconds {
				tc.points[i].at = start.Add(time.Duration(sec) * time.Second)
			}
			s := summarize(tc.points, tc.gaps, start, start.Add(time.Duration(tc.end)*time.Second))
			got, err := json.Marshal(s)
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}
