package lock

// What the runs in line need from one that has the host.

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDemand(t *testing.T) {
	x, y, z := "/rr/x", "/rr/y", "/rr/z"
	full := []string{x, "/2", "/3", "/4"}
	self := newcomer(x, 4)
	tests := []struct {
		name  string
		state hostState
		want  Demand
	}{
		{"whole, nobody waits", wholeHost(), DemandNone},
		{"whole, one waits for a slot", wholeHost(sharing(1, y, 4)), DemandHost},
		{"whole, an older rr waits", wholeHost(olderRR(1, y)), DemandHost},
		{"whole, one counts on another host", wholeHost(elsewhere(exclusive(1, y))), DemandHost},
		{"whole, one of its own directory waits", wholeHost(sharing(1, x, 4)), DemandNone},
		{"whole, one of a directory around its own waits", wholeHost(exclusive(1, "/rr")), DemandNone},
		{"whole, an older rr of its own directory waits", wholeHost(olderRR(1, x)), DemandNone},
		{"whole, one of its own directory is coming back", wholeHost(comingBack(sharing(1, x, 4))), DemandNone},

		{"shared, nobody waits", sharedHost([]string{x}), DemandNone},
		{"shared, as many wait as slots are free", sharedHost(full[:3], sharing(1, y, 4)), DemandNone},
		{"shared, more wait than slots are free", sharedHost(full[:3], sharing(1, y, 4), sharing(2, z, 4)), DemandSlot},
		{"shared, one waits for a directory in use", sharedHost(full, sharing(1, "/2", 4)), DemandNone},
		{"shared, one of its own directory waits", sharedHost(full, sharing(1, x, 4)), DemandNone},
		{"shared, an exclusive run waits", sharedHost([]string{x}, exclusive(1, y)), DemandHost},
		{"shared, one behind those that share needs it whole", sharedHost(full, sharing(1, y, 4), exclusive(2, z)), DemandHost},
		{"shared, one waits that shares at another value", sharedHost([]string{x}, sharing(1, y, 3)), DemandHost},
		{"shared, an older rr waits", sharedHost([]string{x}, olderRR(1, y)), DemandHost},
		{"shared, an exclusive run counts on another host", sharedHost([]string{x}, elsewhere(exclusive(1, y))), DemandNone},
		{"shared, an older rr is stuck behind a directory in use", sharedHost([]string{x, y}, sharing(1, y, 4), olderRR(2, z)), DemandNone},

		// Once self waits to come back, the older rr sees that 1 is held back.
		{"an older rr behind one of its own directory", sharedHost([]string{x}, sharing(1, x, 4), olderRR(2, z)), DemandHost},
		// This one it can't see, so self would get the host right back.
		{"an older rr behind one of a directory around its own", wholeHost(exclusive(1, "/rr"), olderRR(2, z)), DemandNone},

		{"the host is free", freeHost(exclusive(1, y)), DemandNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.state.demand(self))
		})
	}
}
