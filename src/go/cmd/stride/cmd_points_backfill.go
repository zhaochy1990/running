package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhaochy1990/stride/internal/storage"
)

func newPointsBackfillCmd() *cobra.Command {
	var options storage.NewcomerBackfillOptions
	var before string
	var apply bool
	cmd := &cobra.Command{
		Use:   "points-backfill",
		Short: "Preview or apply one page of historical newcomer points",
		Long: "Reads STRIDE_POINTS_BACKFILL_MYSQL_DSN and emits a JSON report for one page. " +
			"Preview is read-only. To resume, reuse the original scope and pass resume_after as --after-user.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cutoff, err := time.Parse(time.RFC3339, before)
			if err != nil {
				return fmt.Errorf("--before requires an RFC3339 registration cutoff")
			}
			options.Before = cutoff
			if apply != (options.BatchID != "") {
				return errors.New("--apply and --batch-id must be supplied together")
			}
			dsn := os.Getenv("STRIDE_POINTS_BACKFILL_MYSQL_DSN")
			if dsn == "" {
				return errors.New("STRIDE_POINTS_BACKFILL_MYSQL_DSN is required")
			}
			store, err := storage.Open(dsn)
			if err != nil {
				return err
			}
			defer store.Close()
			report, err := store.BackfillNewcomerPoints(cmd.Context(), options)
			if report != nil {
				err = errors.Join(err, json.NewEncoder(cmd.OutOrStdout()).Encode(report))
			}
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&options.AuthSchema, "auth-schema", "", "Auth schema on the same MySQL instance, for example auth_testing")
	flags.StringVar(&before, "before", "", "include accounts registered strictly before this RFC3339 timestamp")
	flags.StringVar(&options.FromUser, "from-user", "", "first account UUID to include")
	flags.StringVar(&options.ThroughUser, "through-user", "", "last account UUID to include")
	flags.StringVar(&options.AfterUser, "after-user", "", "resume strictly after this account UUID")
	flags.IntVar(&options.Limit, "limit", storage.DefaultNewcomerBackfillLimit, "maximum accounts in this page (1–500)")
	flags.BoolVar(&apply, "apply", false, "write eligible rewards to the points ledger")
	flags.StringVar(&options.BatchID, "batch-id", "", "UUID for auditing and resuming an apply batch")
	return cmd
}
