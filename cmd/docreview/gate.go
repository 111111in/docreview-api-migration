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
	out := flags.String("out", "", "Also save the verification evidence to a JSON file")
	if err := flags.Parse(args); err != nil {
		return false, err
	}
	if *configPath == "" || *base == "" || *head == "" || flags.NArg() != 0 {
		return false, fmt.Errorf("gate requires -config FILE, -base SHA and -head SHA")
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
	result, err := migration.CheckRetirement(ctx, config, *base, *head, os.Getenv("DOCREVIEW_GITHUB_TOKEN"))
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
