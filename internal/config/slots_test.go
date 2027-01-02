package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
)

// loadHostWith loads a global config whose host has the given extra line, and
// checks it as a run does.
func loadHostWith(t *testing.T, kind, line string) (*GlobalConfig, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".rr"), 0o755))
	yaml := "version: 1\nhosts:\n  runner:\n    " + kind + "\n    " + line + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(home, ".rr", "config.yaml"), []byte(yaml), 0o644))
	global, err := LoadGlobal()
	if err != nil {
		return nil, err
	}
	return global, ValidateGlobal(global)
}

func TestHostSlots(t *testing.T) {
	kinds := map[string]string{"remote": "ssh: [runner]\n    dir: ~/rr", "local": "local: true"}
	tests := []struct {
		name    string
		slots   string
		want    int
		wantErr string
	}{
		{name: "unset is one", want: 1},
		{name: "one", slots: "1", want: 1},
		{name: "several", slots: "4", want: 4},
		{name: "the most", slots: "1000", want: 1000},
		{name: "one too many", slots: "1001", wantErr: "'hosts[runner]' slots is 1001, but it needs to be a whole number from 1 to 1000"},
		{name: "the highest int", slots: "9223372036854775807", wantErr: "'hosts[runner]' slots is 9223372036854775807"},
		{name: "more than an int holds", slots: "99999999999999999999", wantErr: "'hosts[runner]' slots is 1e+20, but it needs to be a whole number from 1 to 1000"},
		{name: "zero", slots: "0", wantErr: "'hosts[runner]' slots is 0"},
		{name: "negative", slots: "-2", wantErr: "'hosts[runner]' slots is -2"},
		{name: "quoted", slots: `"2"`, want: 2},
		{name: "quoted zero", slots: `"0"`, wantErr: `'hosts[runner]' slots is "0"`},
		{name: "a negative fraction that's whole", slots: "-1.0", wantErr: "'hosts[runner]' slots is -1"},
		{name: "no value", slots: "null", want: 1},
		{name: "not a number", slots: "many", wantErr: `'hosts[runner]' slots is "many", but it needs to be a whole number from 1 to 1000`},
		{name: "empty", slots: `""`, wantErr: `'hosts[runner]' slots is ""`},
		{name: "a fraction", slots: "2.5", wantErr: "'hosts[runner]' slots is 2.5"},
		{name: "a fraction under one", slots: "0.5", wantErr: "'hosts[runner]' slots is 0.5"},
		{name: "a boolean", slots: "true", wantErr: "'hosts[runner]' slots is true"},
		{name: "no limit", slots: ".inf", wantErr: "'hosts[runner]' slots is +Inf"},
	}
	for kind, settings := range kinds {
		for _, tt := range tests {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				line := ""
				if tt.slots != "" {
					line = "slots: " + tt.slots
				}
				global, err := loadHostWith(t, settings, line)
				if tt.wantErr != "" {
					require.Error(t, err)
					assert.True(t, errors.IsCode(err, errors.ErrConfig), "got %v", err)
					assert.Contains(t, err.Error(), tt.wantErr)
					assert.Contains(t, err.Error(), "config.yaml, set slots to how many runs may use the host at once")
					assert.NotContains(t, err.Error(), "YAML syntax")
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tt.want, global.Hosts["runner"].SlotCount())
			})
		}
	}
}

// Commands such as `rr host add` write the whole config back.
func TestHostSlots_SurviveSaving(t *testing.T) {
	global, err := loadHostWith(t, "local: true", "slots: 4")
	require.NoError(t, err)
	global.Hosts["other"] = Host{SSH: []string{"other"}, Dir: "~/rr"}
	require.NoError(t, SaveGlobal(global))

	saved, err := LoadGlobal()
	require.NoError(t, err)
	assert.Equal(t, 4, saved.Hosts["runner"].SlotCount())
	assert.Nil(t, saved.Hosts["other"].Slots, "an unset value isn't written")
}

func TestTaskExclusive_OnEveryKindOfTask(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".rr.yaml")
	yaml := `version: 1
tasks:
  plain: {run: "true"}
  single: {run: "true", exclusive: true}
  steps: {steps: [{run: "true"}], exclusive: true}
  sharded: {run: "true", shards: 2, exclusive: true}
  parallel: {parallel: [plain], exclusive: true}
  depends: {depends: [plain], exclusive: true}
`
	require.NoError(t, os.WriteFile(path, []byte(yaml), 0o644))
	cfg, err := Load(path)
	require.NoError(t, err)
	require.NoError(t, Validate(cfg))
	assert.Empty(t, cfg.Warnings)
	for name, task := range cfg.Tasks {
		assert.Equal(t, name != "plain", task.Exclusive, name)
	}
}

// The lock and the commands can take a '..' after a symlink for different
// directories, and then two runs share one without knowing.
func TestHostSlots_DirWithDots(t *testing.T) {
	tests := []struct {
		dir     string
		slots   int
		refused bool
	}{
		{"~/link/../app", 2, true},
		{"../app", 2, true},
		{"~/..", 2, true},
		{"~/link/../app", 1, false}, // one run at a time, whatever it is
		{"~/a..b/..app", 2, false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s with %d slots", tt.dir, tt.slots), func(t *testing.T) {
			_, err := loadHostWith(t, "ssh: [runner]\n    dir: "+tt.dir, fmt.Sprintf("slots: %d", tt.slots))
			if !tt.refused {
				require.NoError(t, err)
				return
			}
			assert.True(t, errors.IsCode(err, errors.ErrConfig), "got %v", err)
			assert.ErrorContains(t, err, "host 'runner' has slots: 2 and a '..' in its dir ("+tt.dir+")")
		})
	}
}
