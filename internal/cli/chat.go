package cli

import (
	"fmt"
	"strings"

	"github.com/skamensky/google-automation/internal/googlecache"
	"github.com/skamensky/google-automation/internal/googlechat"
	"github.com/spf13/cobra"
)

func newChatCommand(cfg *appConfig) *cobra.Command {
	cmd := &cobra.Command{Use: "chat", Short: "Read Google Talk history archived in Gmail"}
	var account, input, output string
	export := &cobra.Command{
		Use: "export", Short: "Export individual messages in time order from the cloud cache or a Gmail export directory",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			account = strings.ToLower(strings.TrimSpace(account))
			if account == "" || output == "" {
				return fmt.Errorf("--account and --output are required")
			}
			var rows []googlechat.Row
			var err error
			if input != "" {
				rows, err = googlechat.ReadArchive(input, account)
			} else {
				rows, err = googlecache.Chats(cmd.Context(), account)
			}
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				return fmt.Errorf("no archived chat messages found for %s", account)
			}
			if err = googlechat.Write(output, rows, cfg.jsonOutput); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Exported %d messages\n", len(rows))
			return nil
		},
	}
	export.Flags().StringVar(&account, "account", "", "mailbox to query, or owner of the supplied archive")
	export.Flags().StringVar(&input, "input", "", "read a gmail export directory offline instead of querying the cache")
	export.Flags().StringVarP(&output, "output", "o", "", "destination for a transcript or --json message array")
	cmd.AddCommand(export)
	return cmd
}
