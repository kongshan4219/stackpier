package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/config"
	remotessh "github.com/kongshan4219/stackpier/internal/remote/ssh"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
)

const (
	readHeaderTimeout = 10 * time.Second
	shutdownTimeout   = 5 * time.Second
	dataDirPerm       = 0o700
)

type runOptions struct {
	configPath         string
	listenAddrOverride string
	onListen           func(addr string)
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	cfgPath, err := config.DefaultPath()
	if err != nil {
		logger.Error("failed to resolve default config path", slog.Any("error", err))
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = run(ctx, runOptions{configPath: cfgPath}, logger)
	stop()
	if err != nil {
		logger.Error("stackpier exited with error", slog.Any("error", err))
		os.Exit(1)
	}
}

func run(ctx context.Context, opts runOptions, logger *slog.Logger) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if logger == nil {
		logger = slog.Default()
	}

	cfg, created, err := config.LoadOrCreate(opts.configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	if created {
		logger.Info("auto-created default config file", slog.String("config_path", opts.configPath))
	}
	logger.Info(
		"loaded configuration",
		slog.String("config_path", opts.configPath),
		slog.String("summary", cfg.RedactedString()),
	)

	if err := os.MkdirAll(cfg.DataDir, dataDirPerm); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}

	db, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	dbClosed := false
	closeDB := func() error {
		if dbClosed {
			return nil
		}
		dbClosed = true
		return db.Close()
	}
	defer func() {
		_ = closeDB()
	}()

	synced, err := store.SyncMasterKey(ctx, db, cfg.MasterKey)
	if err != nil {
		return fmt.Errorf("sync master_key: %w", err)
	}
	logger.Info("synced master_key with store", slog.Bool("updated", synced))

	sshClient := remotessh.NewClient()
	serverRepo := server.NewRepository(db)
	serverSvc := server.NewService(
		serverRepo,
		sshClient,
		cfg.MonitorDefaultIntervalSec,
		cfg.ProbeTimeoutSec,
		logger,
	)

	handler := api.NewRouter(cfg.MasterKey, logger, func(mux *http.ServeMux) {
		api.RegisterServerRoutes(mux, serverSvc)
	})

	listenAddr := cfg.ListenAddr
	if opts.listenAddrOverride != "" {
		listenAddr = opts.listenAddrOverride
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listenAddr, err)
	}
	boundAddr := ln.Addr().String()

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
	}

	serveErrCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErrCh <- err
	}()

	logger.Info("http server listening", slog.String("addr", boundAddr))
	if opts.onListen != nil {
		opts.onListen(boundAddr)
	}

	var runErr error
	select {
	case err := <-serveErrCh:
		if err != nil {
			runErr = fmt.Errorf("http server stopped unexpectedly: %w", err)
		}
	case <-ctx.Done():
		logger.Info("shutdown signal received, stopping http server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		shutdownErr := srv.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			_ = srv.Close()
		}
		serveErr := <-serveErrCh
		if shutdownErr != nil {
			runErr = fmt.Errorf("shutdown http server: %w", shutdownErr)
		} else if serveErr != nil {
			runErr = fmt.Errorf("http server serve error: %w", serveErr)
		}
	}

	if err := closeDB(); err != nil {
		if runErr == nil {
			runErr = fmt.Errorf("close store: %w", err)
		} else {
			logger.Error("failed to close store during shutdown", slog.Any("error", err))
		}
	}

	if runErr == nil {
		logger.Info("stackpier stopped gracefully")
	}
	return runErr
}
