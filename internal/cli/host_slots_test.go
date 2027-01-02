package cli

// A host's slots in `rr host add` and `rr host list`.

import (
	"encoding/json"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
)

// runHostAdd runs `rr host add` with args. Flags that take a list would keep
// their values, so args can't have any.
func runHostAdd(t *testing.T, args ...string) (stdout string, err error) {
	t.Helper()
	t.Cleanup(func() {
		hostAddCmd.Flags().Visit(func(f *pflag.Flag) {
			if f.Name != "slots" {
				require.NoError(t, f.Value.Set(f.DefValue))
			}
			f.Changed = false
		})
		hostAddSlots = nil
	})
	require.NoError(t, hostAddCmd.ParseFlags(args))
	stdout = captureStdout(t, func() { err = hostAddCmd.RunE(hostAddCmd, nil) })
	return stdout, err
}

func TestHostAdd_Slots(t *testing.T) {
	kinds := map[string][]string{
		"remote": {"--name", "runner", "--ssh", "runner.example", "--dir", "~/rr", "--skip-probe"},
		"local":  {"--name", "runner", "--local"},
	}
	for kind, flags := range kinds {
		t.Run(kind, func(t *testing.T) {
			t.Run("saves them", func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				withStructuredOutput(t)
				stdout, err := runHostAdd(t, append(flags, "--slots", "4")...)
				require.NoError(t, err)
				assert.Contains(t, stdout, `"slots": 4`)
				cfg, err := config.LoadGlobal()
				require.NoError(t, err)
				assert.Equal(t, 4, cfg.Hosts["runner"].SlotCount())
			})
			t.Run("leaves them out when they're not given", func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				withStructuredOutput(t)
				stdout, err := runHostAdd(t, flags...)
				require.NoError(t, err)
				assert.NotContains(t, stdout, "slots")
				cfg, err := config.LoadGlobal()
				require.NoError(t, err)
				assert.Contains(t, cfg.Hosts, "runner")
				assert.Nil(t, cfg.Hosts["runner"].Slots)
			})
			for _, slots := range []string{"0", "-1", "1001"} {
				t.Run("refuses "+slots, func(t *testing.T) {
					t.Setenv("HOME", t.TempDir())
					_, err := runHostAdd(t, append(flags, "--slots", slots)...)
					rrErr := requireConfigError(t, err)
					assert.Equal(t, "--slots is "+slots+", but it needs to be a whole number from 1 to 1000", rrErr.Message)
					cfg, err := config.LoadGlobal()
					require.NoError(t, err)
					assert.Empty(t, cfg.Hosts)
				})
			}
		})
	}
}

func TestHostAdd_SlotsTakesANumber(t *testing.T) {
	err := hostAddCmd.ParseFlags([]string{"--slots", "two"})
	assert.EqualError(t, err, `invalid argument "two" for "--slots" flag: it needs to be a whole number from 1 to 1000`)
}

func TestHostList_Slots(t *testing.T) {
	writeGlobalConfig(t, `version: 1
hosts:
  four: {ssh: [four], dir: ~/rr, slots: 4}
  one: {ssh: [one], dir: ~/rr, slots: 1}
  unset: {local: true}
`)
	t.Chdir(t.TempDir())

	withStructuredOutput(t)
	stdout := captureStdout(t, func() { require.NoError(t, hostList()) })
	var listed struct {
		Data struct{ Hosts []map[string]any }
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &listed))
	slots := map[string]any{}
	for _, h := range listed.Data.Hosts {
		slots[h["name"].(string)] = h["slots"]
	}
	assert.Equal(t, map[string]any{"four": 4.0, "one": nil, "unset": nil}, slots)

	withPrettyOutput(t)
	stdout = captureStdout(t, func() { require.NoError(t, hostList()) })
	assert.Contains(t, stdout, "four\n  └─ four\n  dir: ~/rr\n  slots: 4\n\none\n  └─ one\n  dir: ~/rr\n\n")
}
