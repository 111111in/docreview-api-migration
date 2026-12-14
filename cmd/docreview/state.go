package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"docreview/internal/migration"
)

func openPostgres(ctx context.Context, allowLocal bool) (*migration.PostgresStore, error) {
	dsn := os.Getenv("DOCREVIEW_POSTGRES_DSN")
	if dsn == "" {
		return nil, fmt.Errorf("set DOCREVIEW_POSTGRES_DSN for PostgreSQL storage")
	}
	return migration.OpenPostgres(ctx, dsn, allowLocal)
}

func importState(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("import-state", flag.ContinueOnError)
	path := flags.String("state", "", "Existing local migration state directory")
	allowLocalPostgres := flags.Bool("allow-local-postgres", false, "Allow local-only PostgreSQL connections without mandatory certificate verification")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *path == "" || flags.NArg() != 0 {
		return fmt.Errorf("import-state requires -state DIR")
	}
	info, err := os.Stat(*path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("state path must be a directory")
	}
	store, err := openPostgres(ctx, *allowLocalPostgres)
	if err != nil {
		return err
	}
	defer store.Close()
	created, existing, err := store.ImportLocalState(*path)
	if reportErr := json.NewEncoder(os.Stdout).Encode(map[string]int{"imported": created, "existing": existing}); err == nil {
		err = reportErr
	}
	return err
}
