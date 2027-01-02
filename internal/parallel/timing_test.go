package parallel

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPhaseDurations_SecondsPrintInMilliseconds(t *testing.T) {
	data, err := json.Marshal(PhaseDurations{
		Queue: 2764*time.Millisecond + 300*time.Microsecond,
		Exec:  17203 * time.Millisecond,
	}.Seconds())
	require.NoError(t, err)

	assert.Equal(t, `{"connect_s":0,"queue_s":2.764,"sync_s":0,"setup_s":0,"exec_s":17.203}`, string(data))
}

// A host's exec_s is the time it was busy. Subtasks one after another add up,
// and time in which several ran counts once.
func TestBusyTimes(t *testing.T) {
	start := time.Now()
	ran := func(host string, from, to float64) TaskResult {
		at := func(s float64) time.Time { return start.Add(time.Duration(s * float64(time.Second))) }
		return TaskResult{Host: host, Ran: true, StartTime: at(from), EndTime: at(to), Duration: at(to).Sub(at(from))}
	}
	tests := []struct {
		name    string
		results []TaskResult
		want    float64
	}{
		{"one after another", []TaskResult{ran("a", 0, 2), ran("a", 3, 4)}, 3},
		{"side by side", []TaskResult{ran("a", 0, 4), ran("a", 0, 4)}, 4},
		{"one inside another", []TaskResult{ran("a", 1, 2), ran("a", 0, 4)}, 4},
		{"partly at once, reported in another order", []TaskResult{ran("a", 1, 5), ran("a", 0, 2), ran("a", 6, 7)}, 6},
		{"one that never ran", []TaskResult{ran("a", 0, 2), {Host: "a", StartTime: start, EndTime: start.Add(time.Hour)}}, 2},
		{"another host at the same time", []TaskResult{ran("a", 0, 2), ran("b", 0, 9)}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.InDelta(t, tt.want, busyTimes(tt.results)["a"].Seconds(), 0.001)
		})
	}
}
