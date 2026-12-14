package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"docreview/internal/migration"
)

func checkRetirement(ctx context.Context, args []string) (bool, error) {
	flags := flag.NewFlagSet("gate", flag.ContinueOnError)
	configPath := flags.String("config", "", "Trusted JSON provider and consumer registry")
	repo := flags.String("repo", "", "Override the provider Git checkout")
	base := flags.String("base", "", "Provider PR base commit SHA")
	head := flags.String("head", "", "Provider PR head commit SHA")
	pull := flags.Int("pull", 0, "PR number for a fresh guarded merge")
	merge := flags.Bool("merge", false, "Merge the exact verified pull request head")
	branch := flags.String("target-branch", "", "Explicit target branch for the guarded merge")
	out := flags.String("out", "", "Also save the verification evidence to a JSON file")
	if err := flags.Parse(args); err != nil {
		return false, err
	}
	plain := !*merge && *base != "" && *head != "" && *pull == 0 && *branch == ""
	guarded := *merge && *pull > 0 && *branch != "" && *base == "" && *head == ""
	if *configPath == "" || flags.NArg() != 0 || (!plain && !guarded) {
		return false, fmt.Errorf("gate requires -config FILE and either -base SHA -head SHA or -merge -pull NUMBER -target-branch BRANCH")
	}
	config, err := migration.LoadConfig(*configPath)
	if err != nil {
		return false, err
	}
	if *repo != "" {
		config.Provider.Repo = *repo
	}
	if err := configureGoSDK(ctx); err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var result *migration.GateReport
	readToken := os.Getenv("DOCREVIEW_GITHUB_TOKEN")
	if guarded {
		result, err = migration.VerifyAndMergeRetirement(ctx, config, *pull, *branch, readToken, os.Getenv("DOCREVIEW_MERGE_TOKEN"))
	} else {
		result, err = migration.CheckRetirement(ctx, config, *base, *head, readToken)
	}
	if err != nil {
		return false, err
	}
	evidence, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return false, err
	}
	evidence = append(evidence, '\n')
	if *out != "" {
		if err := os.WriteFile(*out, evidence, 0644); err != nil {
			return false, err
		}
	}
	_, err = os.Stdout.Write(evidence)
	return !result.Ready, err
}
