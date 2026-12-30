package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The local host's shell starts in the home directory, so a relative --config
// used to run tasks there, and one with .. above it. Setup and the task both
// have to start in the config's directory (#358).
func TestRelativeConfig_LocalTaskRunsInProjectRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local client uses a POSIX shell")
	}
	writeGlobalConfig(t, "version: 1\nhosts:\n  here: {local: true}\n")
	project := inProject(t, `
version: 1
hosts: [here]
lock: {enabled: false}
tasks:
  group: {setup: 'pwd -P > "$OUT/setup"', parallel: [show]}
  show: {run: 'pwd -P > "$OUT/exec"'}
`)
	want, err := filepath.EvalSymlinks(project)
	require.NoError(t, err)
	sub := filepath.Join(project, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))

	for _, tt := range []struct{ name, cwd, config string }{
		{"in the current directory", project, ".rr.yaml"},
		{"from a subdirectory", sub, "../.rr.yaml"},
		{"absolute", sub, filepath.Join(project, ".rr.yaml")},
	} {
		for task, phases := range map[string][]string{
			"group": {"setup", "exec"},
			"show":  {"exec"},
		} {
			t.Run(tt.name+"/"+task, func(t *testing.T) {
				out := t.TempDir()
				t.Setenv("OUT", out)
				got := runRR(t, tt.cwd, "", "--config", tt.config, task)
				require.Zero(t, got.code, got.stderr)
				for _, phase := range phases {
					dir, err := os.ReadFile(filepath.Join(out, phase))
					require.NoError(t, err, got.stderr)
					assert.Equal(t, want, strings.TrimSpace(string(dir)), phase)
				}
			})
		}
	}
}
