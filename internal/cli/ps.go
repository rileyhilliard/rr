package cli

import "github.com/spf13/cobra"

// PsOptions holds options for the ps command.
type PsOptions struct {
	Host string // only this host; empty for all
}

var psHostFlag string

var psCmd = &cobra.Command{
	Use:     "ps",
	Aliases: []string{"locks"},
	Args:    cobra.NoArgs,
	Short:   "Show what is running on each host and who is waiting",
	RunE: func(cmd *cobra.Command, args []string) error {
		return psCommand(PsOptions{Host: psHostFlag})
	},
}

func init() {
	psCmd.Flags().StringVar(&psHostFlag, "host", "", "show a single host (default: all project hosts)")
	rootCmd.AddCommand(psCmd)
}

// psCommand reports each host's holder and queue.
func psCommand(opts PsOptions) error {
	return nil
}
