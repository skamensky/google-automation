package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/skamensky/google-automation/internal/googleauth"
	"github.com/skamensky/google-automation/internal/googlecache"
	"github.com/spf13/cobra"
)

func newCacheCommand(cfg *appConfig) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cache",
		Short: "Search the copy of Gmail, contacts and the Drive file list in the personal cloud with SQL, and keep it up to date",
		Long: "Search the copy of Gmail, contacts and the Drive file list in the personal cloud with SQL, and keep it up to date.\n" +
			"All output is JSON. This is not the local response cache that --no-cache and --cache-dir set.",
	}
	cmd.AddCommand(newCacheQueryCommand(), newCacheStatusCommand(), newCacheSyncCommand(cfg))
	return cmd
}

func newCacheQueryCommand() *cobra.Command {
	var params []string
	var limit int
	cmd := &cobra.Command{
		Use:   "query SQL|-",
		Short: "Run one SELECT; - reads it from standard input",
		Long: "Run one SELECT; - reads it from standard input. The login can only read these tables:\n" +
			"  gmail_messages, gmail_attachments, gmail_labels, contacts, contact_groups, drive_files, syncs\n" +
			"The answer is {\"rows\", \"count\", \"truncated\", \"ms\"}.",
		Example: `  google-automation cache query --param '%חשמל%' "select id, received_at, subject from gmail_messages where subject ilike \$1 order by received_at desc"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sql := args[0]
			if sql == "-" {
				data, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return err
				}
				sql = string(data)
			}
			answer, err := googlecache.Query(cmd.Context(), sql, params, limit)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(string(answer)))
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&params, "param", nil, "value for $1, $2 and so on; repeatable")
	cmd.Flags().IntVar(&limit, "limit", 200, "most rows to return, up to 10000")
	return cmd
}

func newCacheStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show when each source last synced, its last error and its size",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rows, err := googlecache.Status(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(rows))
			return nil
		},
	}
}

func newCacheSyncCommand(cfg *appConfig) *cobra.Command {
	var account string
	var full bool
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Copy what changed in Gmail, contacts and Drive since the last sync; the first one copies everything",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if account == "" {
				return errors.New("--account is required")
			}
			result, err := googlecache.Sync(cmd.Context(), googlecache.Options{
				Account: account, Full: full, LockFile: filepath.Join(cfg.cacheDir, "cloud-sync.lock"),
				Auth: googleauth.Config{CredentialsFile: cfg.credentialsFile, TokenFile: cfg.tokenFile, NoBrowser: true},
				Log:  func(format string, args ...any) { fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...) },
			})
			if result != nil {
				if err := json.NewEncoder(cmd.OutOrStdout()).Encode(result); err != nil {
					return err
				}
			}
			return err
		},
	}
	cmd.Flags().StringVar(&account, "account", "", "address of the signed-in account, as a check")
	cmd.Flags().BoolVar(&full, "full", false, "compare with a complete listing now instead of once a week")
	return cmd
}
