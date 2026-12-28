//go:build !windows

package host_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	rrexec "github.com/rileyhilliard/rr/internal/exec"
	"github.com/rileyhilliard/rr/internal/host"
)

// rr takes the login shell's exit to mean the command is done, and kills what's
// left, so on an interrupt the shell must outlive a command that's cleaning up.
// zsh didn't: it left a pipeline as soon as the last process in it died.
func TestLocalCommand_ShellOutlivesInterruptedCleanup(t *testing.T) {
	builders := map[string]func(cmd, shell string) string{
		"run": func(cmd, shell string) string {
			return rrexec.BuildRemoteCommand(cmd, &config.Host{Shell: shell + " -c", Local: true})
		},
		"task": func(cmd, _ string) string { return rrexec.BuildCommand(cmd, nil, "", nil) },
	}
	for _, name := range []string{"sh", "bash", "dash", "zsh"} {
		shell, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		for builder, build := range builders {
			t.Run(name+"/"+builder, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				script := filepath.Join(dir, "slow-cleanup.sh")
				require.NoError(t, os.WriteFile(script, []byte(`cd "$(dirname "$0")"
trap 'sleep 0.5; touch cleaned; exit 0' INT
touch ready
while :; do sleep 0.05; done
`), 0o644))
				exists := func(name string) bool {
					_, err := os.Stat(filepath.Join(dir, name))
					return err == nil
				}

				cmd := fmt.Sprintf("sh '%s' 2>&1 | cat; touch '%s'", script, filepath.Join(dir, "next"))
				command := host.LocalCommand(context.Background(), shell, build(cmd, shell))
				require.NoError(t, command.Start())
				t.Cleanup(func() { _ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL) })
				require.Eventually(t, func() bool { return exists("ready") }, 10*time.Second, 10*time.Millisecond)
				require.NoError(t, syscall.Kill(-command.Process.Pid, syscall.SIGINT))
				_ = command.Wait() // its exit status depends on the shell

				assert.True(t, exists("cleaned"), "the shell exited during the cleanup")
				if name == "bash" {
					assert.True(t, exists("next"), "bash goes on after a command that handled the interrupt")
				}
			})
		}
	}
}
