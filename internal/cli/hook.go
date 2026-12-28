package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/hook"
	"github.com/spf13/cobra"
)

// hookRefused is the exit code that makes a coding agent drop its command and
// read stderr instead. Every other code lets the command run.
const hookRefused = 2

var hookCmd = &cobra.Command{
	Use:   "hook",
	Args:  cobra.NoArgs,
	Short: "Point coding agents from local commands to rr tasks",
	Long: `Stop a coding agent from running tests on this machine when an rr task can run
them on a host, and tell it the rr command to use.

Claude Code and Codex run this before each shell command. It reads the command
as JSON on stdin, and exits 2 with a message on stderr to refuse it or 0 to let
it run. Anything it can't read is let through.

1. List the commands each task stands in for, in .rr.yaml:

  tasks:
    test:
      run: npx vitest run {args}
      replaces: [vitest run]                          # anywhere in the project
    test-web:
      run: cd apps/web && npm test -- {args}
      replaces: [{command: npm test, in: apps/web}]   # in one directory

2. Add the hook to .claude/settings.json for Claude Code, and to
   .codex/hooks.json for Codex:

  {
    "hooks": {
      "PreToolUse": [
        {
          "matcher": "Bash",
          "hooks": [{ "type": "command", "command": "rr hook" }]
        }
      ]
    }
  }

RR_LOCAL=1 in front of a command runs it on this machine, along with everything
after it on the same line. So does CI being set, or having no host configured.`,
	// Replaces the root's, which prints config warnings on stderr. They would
	// end up in front of the refusal the agent reads.
	PersistentPreRun: func(*cobra.Command, []string) {},
	RunE: func(cmd *cobra.Command, args []string) error {
		if code := runHook(os.Stdin, os.Stderr); code != 0 {
			return errors.NewExitError(code)
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(hookCmd)
}

// runHook reads a PreToolUse payload from stdin and returns the exit code:
// hookRefused with the reason on stderr, or 0.
func runHook(stdin io.Reader, stderr io.Writer) (exitCode int) {
	// A Go panic exits with 2, which would refuse the agent's command.
	defer func() {
		if failure := recover(); failure != nil {
			fmt.Fprintf(stderr, "rr hook: let this command run without checking it: internal error: %v\n", failure)
			exitCode = 0
		}
	}()

	payload, err := io.ReadAll(stdin)
	if err != nil {
		fmt.Fprintf(stderr, "rr hook: let this command run without checking it: can't read stdin: %v\n", err)
		return 0
	}
	// Without a working directory, only a payload that names one is judged.
	dir, _ := os.Getwd()

	decision := hook.Decide(hook.Input{
		Payload:     payload,
		Dir:         dir,
		Getenv:      os.Getenv,
		LoadProject: loadHookProject,
	})
	if decision.Refusal != "" {
		fmt.Fprintln(stderr, decision.Refusal)
		return hookRefused
	}
	if decision.Note != "" {
		fmt.Fprintf(stderr, "rr hook: %s\n", decision.Note)
	}
	return 0
}

// loadHookProject loads the project that contains dir. It returns nil when
// there's nothing for the hook to do there: no project, no task with
// 'replaces', or no host to run on. It fails when the config is invalid, or
// names a host that isn't configured on this machine.
func loadHookProject(dir string) (*hook.Project, error) {
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil, nil // the command creates it first, or fails by itself
	}
	resolved, err := loadResolvedFrom(dir)
	if err != nil {
		return nil, err
	}
	if resolved.ProjectRoot == "" || !replacesCommands(resolved.Project) {
		return nil, nil
	}
	if len(resolved.Global.Hosts) == 0 || config.ProjectLocalMode(resolved) {
		return nil, nil
	}
	if err := config.ValidateResolved(resolved); err != nil {
		return nil, err
	}
	return &hook.Project{Root: resolved.ProjectRoot, Config: resolved.Project}, nil
}

// loadResolvedFrom loads the config as a run started in dir would. The config
// search starts at the working directory, so it moves there and back.
func loadResolvedFrom(dir string) (*config.ResolvedConfig, error) {
	if before, err := os.Getwd(); err == nil {
		defer os.Chdir(before)
	}
	if err := os.Chdir(dir); err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrConfig,
			"Can't open the command's directory "+dir,
			"Check that you can read it.")
	}
	return config.LoadResolved("")
}

func replacesCommands(project *config.Config) bool {
	for name := range project.Tasks {
		if len(project.Tasks[name].Replaces) > 0 {
			return true
		}
	}
	return false
}
