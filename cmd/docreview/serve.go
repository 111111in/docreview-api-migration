package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"docreview/internal/migration"
	"docreview/internal/review"
)

func serveMigrations(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	configPath := flags.String("config", "", "JSON provider and consumer registry")
	statePath := flags.String("state", "out/migrations", "Persistent migration state directory")
	storeKind := flags.String("store", "local", "Migration storage: local or postgres")
	allowLocalPostgres := flags.Bool("allow-local-postgres", false, "Allow local-only PostgreSQL connections without mandatory certificate verification")
	address := flags.String("listen", "127.0.0.1:8080", "HTTP listen address")
	tlsCert := flags.String("tls-cert", "", "Server TLS certificate for direct HTTPS")
	tlsKey := flags.String("tls-key", "", "Server TLS private key for direct HTTPS")
	accessPath := flags.String("access", "", "JSON workspace identities and upstream repository permissions")
	webhookPath := flags.String("webhooks", "", "JSON repository-to-webhook-secret environment variable mapping")
	webhookSources := flags.String("webhook-sources", "", "Comma-separated CIDRs for direct GitHub webhook senders or an enforcing proxy")
	localReview := flags.Bool("local-review", false, "Enable one local demo identity on a loopback address")
	mode := flags.String("mode", review.Links, "Provider documentation mode: rules, context, links, or model")
	retirementInterval := flags.Duration("retirement-interval", time.Minute, "Reevaluation interval for tracked API retirements")
	retirementWorkers := flags.Int("retirement-workers", 2, "Maximum concurrent retirement evaluations")
	evidenceRetention := flags.Duration("evidence-retention", 0, "Expire terminal artifacts after this duration (zero disables)")
	llm := registerModel(flags)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *configPath == "" || flags.NArg() != 0 {
		return fmt.Errorf("serve requires -config FILE and accepts no positional arguments")
	}
	host, _, err := net.SplitHostPort(*address)
	if err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	loopback := ip != nil && ip.IsLoopback()
	if (*tlsCert == "") != (*tlsKey == "") || !loopback && *tlsCert == "" {
		return fmt.Errorf("non-loopback listeners require both -tls-cert and -tls-key")
	}
	var sourceNets []netip.Prefix
	if *webhookSources != "" {
		for value := range strings.SplitSeq(*webhookSources, ",") {
			prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
			if err != nil || prefix.Bits() == 0 || prefix.Addr().Is4In6() {
				return fmt.Errorf("invalid webhook source CIDR %q", value)
			}
			sourceNets = append(sourceNets, prefix.Masked())
		}
	}
	if !loopback && len(sourceNets) == 0 {
		return fmt.Errorf("non-loopback listeners require -webhook-sources")
	}
	secret, reviewer := os.Getenv("DOCREVIEW_WEBHOOK_SECRET"), os.Getenv("DOCREVIEW_REVIEW_TOKEN")
	registry, err := migration.LoadRegistry(*configPath)
	if err != nil {
		return err
	}
	var access migration.Access
	var webhookKeys migration.WebhookKeys
	switch {
	case *accessPath != "" && !*localReview:
		access, err = migration.LoadAccess(*accessPath, registry)
		if err != nil {
			return err
		}
		if *webhookPath == "" {
			return fmt.Errorf("serve with -access requires -webhooks FILE")
		}
		webhookKeys, err = migration.LoadWebhookKeys(*webhookPath, registry, access)
		if err != nil {
			return err
		}
	case *accessPath == "" && *localReview:
		if *webhookPath != "" || !loopback || len(reviewer) < 32 || len(secret) < 32 || reviewer == secret ||
			os.Getenv("DOCREVIEW_GITHUB_TOKEN") != "" {
			return fmt.Errorf("-local-review requires loopback, distinct webhook and reviewer tokens of at least 32 characters, and no GitHub publishing token")
		}
		access = migration.LocalAccess(reviewer)
		webhookKeys = migration.LocalWebhookKey(secret)
	default:
		return fmt.Errorf("serve requires either -access FILE or explicit -local-review")
	}
	options, err := llm.options(*mode)
	if err != nil {
		return err
	}
	if options.Mode == review.Model && options.ModelMax < 1 {
		return fmt.Errorf("model mode requires a positive model request budget")
	}
	if err := configureGoSDK(ctx); err != nil {
		return err
	}
	var store migration.StateStore
	switch *storeKind {
	case "local":
		store, err = migration.OpenStore(*statePath)
	case "postgres":
		store, err = openPostgres(ctx, *allowLocalPostgres)
	default:
		return fmt.Errorf("unknown migration store %q", *storeKind)
	}
	if err != nil {
		return err
	}
	defer store.Close()
	worker := migration.NewWorker(store, options, os.Getenv("DOCREVIEW_GITHUB_TOKEN"), registry)
	if err := worker.SetEvidenceRetention(*evidenceRetention); err != nil {
		return err
	}
	if err := worker.SetRetirementInterval(*retirementInterval); err != nil {
		return err
	}
	if err := worker.SetRetirementWorkers(*retirementWorkers); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", *address)
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{
		Handler: migration.NewScopedHandler(registry, worker, webhookKeys, access, sourceNets...), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute,
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	httpDone, workerDone := make(chan error, 1), make(chan error, 1)
	go func() {
		if *tlsCert != "" {
			httpDone <- server.ServeTLS(listener, *tlsCert, *tlsKey)
			return
		}
		httpDone <- server.Serve(listener)
	}()
	go func() { workerDone <- worker.Run(ctx) }()
	slog.Info("migration service listening", "address", listener.Addr(), "store", *storeKind)
	var httpErr, workerErr error
	var httpExited, workerExited bool
	select {
	case <-ctx.Done():
	case httpErr = <-httpDone:
		httpExited = true
	case workerErr = <-workerDone:
		workerExited = true
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err := server.Shutdown(shutdown); err != nil {
		server.Close()
	}
	if !httpExited {
		httpErr = <-httpDone
	}
	if !workerExited {
		workerErr = <-workerDone
	}
	if errors.Is(httpErr, http.ErrServerClosed) {
		httpErr = nil
	}
	return errors.Join(httpErr, workerErr)
}
