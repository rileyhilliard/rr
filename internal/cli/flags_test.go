package cli

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseProbeTimeout(t *testing.T) {
	tests := []struct {
		name    string
		flag    string
		want    time.Duration
		wantErr bool
	}{
		{
			name:    "empty string returns zero",
			flag:    "",
			want:    0,
			wantErr: false,
		},
		{
			name:    "valid seconds",
			flag:    "5s",
			want:    5 * time.Second,
			wantErr: false,
		},
		{
			name:    "valid minutes",
			flag:    "2m",
			want:    2 * time.Minute,
			wantErr: false,
		},
		{
			name:    "valid milliseconds",
			flag:    "500ms",
			want:    500 * time.Millisecond,
			wantErr: false,
		},
		{
			name:    "valid complex duration",
			flag:    "1m30s",
			want:    90 * time.Second,
			wantErr: false,
		},
		{
			name:    "invalid format returns error",
			flag:    "5",
			wantErr: true,
		},
		{
			name:    "invalid string returns error",
			flag:    "fast",
			wantErr: true,
		},
		{
			name:    "negative duration",
			flag:    "-5s",
			want:    -5 * time.Second,
			wantErr: false, // Go allows negative durations
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseProbeTimeout(tt.flag)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestValidateLocalAndTag(t *testing.T) {
	tests := []struct {
		name    string
		local   bool
		tag     string
		wantErr bool
	}{
		{
			name:    "both false/empty is valid",
			local:   false,
			tag:     "",
			wantErr: false,
		},
		{
			name:    "local only is valid",
			local:   true,
			tag:     "",
			wantErr: false,
		},
		{
			name:    "tag only is valid",
			local:   false,
			tag:     "gpu",
			wantErr: false,
		},
		{
			name:    "both local and tag is invalid",
			local:   true,
			tag:     "gpu",
			wantErr: true,
		},
		{
			name:    "local with different tag is invalid",
			local:   true,
			tag:     "linux",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateLocalAndTag(tt.local, tt.tag)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "--local and --tag cannot be used together")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
