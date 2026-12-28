package cli

import (
	"io"
	"os"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/spf13/cobra"
)

var hookCmd = &cobra.Command{
	Use:   "hook",
	Args:  cobra.NoArgs,
	Short: "Point coding agents from local commands to rr tasks",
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

// runHook reads a PreToolUse payload from stdin and returns the exit code.
func runHook(stdin io.Reader, stderr io.Writer) int {
	return 0
}
