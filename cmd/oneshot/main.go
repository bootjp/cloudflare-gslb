package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os/signal"
	"syscall"

	"github.com/bootjp/cloudflare-gslb/config"
	"github.com/bootjp/cloudflare-gslb/pkg/gslb"
	"github.com/bootjp/cloudflare-gslb/pkg/priority"
)

func main() {
	configPath := flag.String("config", "config.json", "Path to configuration file")
	dryRun := flag.Bool("dry-run", false, "Probe without updating DNS or sending failover notifications")
	flag.Parse()

	if err := run(*configPath, *dryRun); err != nil {
		log.Fatal(err)
	}
}

func run(path string, dryRun bool) error {
	cfg, err := config.LoadConfig(path)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	cfg.DryRun = cfg.DryRun || dryRun
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	// Let a second interrupt use the default signal behavior while the first
	// cancels the active checks and closes the priority store.
	restore := context.AfterFunc(ctx, stop)
	defer func() {
		restore()
		stop()
	}()

	store, records, err := priority.OpenConfigured(ctx, cfg)
	if err != nil {
		return err
	}
	if store != nil {
		defer func() { _ = store.Close() }()
	}
	service, err := gslb.NewServiceWithPriorities(cfg, store, records)
	if err != nil {
		return fmt.Errorf("create GSLB service: %w", err)
	}

	log.Println("Running one-shot health check...")

	if err := service.RunOneShot(ctx); err != nil {
		return fmt.Errorf("health check failed: %w", err)
	}

	log.Println("One-shot health check completed successfully")
	return nil
}
