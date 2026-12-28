package host

import (
	"testing"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateConnectionForLock(t *testing.T) {
	tests := []struct {
		name    string
		conn    *Connection
		wantErr bool
	}{
		{
			name:    "nil connection",
			conn:    nil,
			wantErr: true,
		},
		{
			name: "nil client",
			conn: &Connection{
				Name:   "test",
				Client: nil,
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateConnectionForLock(tt.conn)
			if tt.wantErr {
				require.Error(t, err)
				assert.True(t, errors.IsCode(err, errors.ErrLockFailed))
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestHasClient(t *testing.T) {
	tests := []struct {
		name string
		conn *Connection
		want bool
	}{
		{
			name: "nil connection",
			conn: nil,
			want: false,
		},
		{
			name: "nil client",
			conn: &Connection{
				Name:   "test",
				Client: nil,
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HasClient(tt.conn)
			assert.Equal(t, tt.want, got)
		})
	}
}
