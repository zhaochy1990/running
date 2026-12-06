package main

import (
	"encoding/json"

	"github.com/spf13/cobra"

	"github.com/zhaochy1990/stride/internal/onboardingsync"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/syncconfig"
)

func newOnboardingMigrationCmd() *cobra.Command {
	var apply bool
	command := &cobra.Command{
		Use:   "onboarding-migrate SESSION_ID",
		Short: "Preview or adopt a terminal legacy onboarding session without starting new sync jobs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := syncconfig.MustLoad()
			store, err := storage.Open(cfg.MySQL.DSN)
			if err != nil {
				return err
			}
			defer store.Close()
			result, err := onboardingsync.MigrateLegacySession(cmd.Context(), store, args[0], apply)
			if err != nil {
				return err
			}
			encode := json.NewEncoder(cmd.OutOrStdout())
			encode.SetIndent("", "  ")
			return encode.Encode(result)
		},
	}
	command.Flags().BoolVar(&apply, "apply", false, "persist the migrated runs for this session")
	return command
}
