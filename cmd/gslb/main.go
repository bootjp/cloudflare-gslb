package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bootjp/cloudflare-gslb/config"
	"github.com/bootjp/cloudflare-gslb/pkg/gslb"
	"github.com/bootjp/cloudflare-gslb/pkg/priority"
	"github.com/bootjp/cloudflare-gslb/pkg/webui"
)

func main() {
	configPath := flag.String("config", "config.json", "Path to configuration file")
	webListen := flag.String("web-listen", "", "Web UI listen address (e.g. 127.0.0.1:8080)")
	webOnly := flag.Bool("web-only", false, "Serve the Web UI and leave DNS checks to oneshot")
	flag.Parse()
	if flag.NArg() == 1 {
		*configPath = flag.Arg(0)
	} else if flag.NArg() > 1 {
		log.Fatal("expected at most one positional configuration path")
	}
	if *webOnly && *webListen == "" {
		log.Fatal("-web-only requires -web-listen")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, *configPath, *webListen, *webOnly)
	stop()
	if err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, path, address string, webOnly bool) error {
	cfg, err := config.LoadConfig(path)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	if raw := os.Getenv("GSLB_HEALTH_TIMEOUT_OVERRIDES"); raw != "" {
		if err := cfg.ApplyHealthTimeoutOverrides(raw); err != nil {
			return fmt.Errorf("apply health check timeout overrides: %w", err)
		}
		log.Print("Applied health check timeout overrides")
	}
	if address != "" && !cfg.SharedPriorities {
		return errors.New("-web-listen requires shared_priorities in the configuration")
	}
	store, records, err := priority.OpenConfigured(ctx, cfg)
	if err != nil {
		return err
	}
	if store != nil {
		defer func() { _ = store.Close() }()
	}
	server, listener, err := openWeb(ctx, address, cfg.DryRun, records, store)
	if err != nil {
		return err
	}
	if listener != nil {
		defer func() { _ = listener.Close() }()
	}

	return runModes(ctx, cfg, store, records, webOnly, server, listener)
}

func runModes(ctx context.Context, cfg *config.Config, store *priority.Store, records []priority.Record, webOnly bool, server *http.Server, listener net.Listener) error {
	if !webOnly {
		service, err := gslb.NewServiceWithPriorities(cfg, store, records)
		if err != nil {
			return err
		}
		checkCtx, cancelChecks := context.WithCancel(ctx)
		defer cancelChecks()
		if err := service.Start(checkCtx); err != nil {
			return err
		}
		defer func() {
			cancelChecks()
			service.Stop()
		}()
	}
	if server == nil {
		<-ctx.Done()
		return nil
	}
	return serveWeb(ctx, server, listener)
}

func openWeb(ctx context.Context, address string, dryRun bool, records []priority.Record, store *priority.Store) (*http.Server, net.Listener, error) {
	if address == "" {
		return nil, nil, nil
	}
	auth, err := webui.FromEnvironment(address)
	if err != nil {
		return nil, nil, err
	}
	handler, err := webui.New(store, records, auth, dryRun)
	if err != nil {
		return nil, nil, err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return nil, nil, err
	}
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 40 * time.Second, IdleTimeout: time.Minute,
	}
	return server, listener, nil
}

func serveWeb(ctx context.Context, server *http.Server, listener net.Listener) error {
	log.Printf("Web UI listening on %s", listener.Addr())
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return err
		}
		return nil
	}
}
