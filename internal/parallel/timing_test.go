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
