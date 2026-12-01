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
	"path/filepath"
	"syscall"
	"time"

	"github.com/gofrs/flock"
	"github.com/kongshan4219/stackpier/internal/api"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/monitor"
	remotessh "github.com/kongshan4219/stackpier/internal/remote/ssh"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/systemd"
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

	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), dataDirPerm); err != nil {
		return fmt.Errorf("create database directory: %w", err)
	}
	dbPath := cfg.DBPath
	if resolved, err := filepath.EvalSymlinks(dbPath); err == nil {
		dbPath = resolved
	} else if !os.IsNotExist(err) {
		return err
	}
	// Keep both locks until workers, SSH and the database have closed. The OS
	// releases ownership on process exit. Never unlink a potentially shared inode.
	for _, name := range []string{filepath.Join(cfg.DataDir, ".stackpier.lock"), dbPath + ".lock"} {
		lock := flock.New(name)
		ok, err := lock.TryLock()
		if err != nil {
			return fmt.Errorf("lock storage %s: %w", name, err)
		}
		if !ok {
			return fmt.Errorf("storage in use: %s", name)
		}
		defer lock.Unlock()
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
	sshClosed := false
	closeSSH := func() error {
		if sshClosed {
			return nil
		}
		sshClosed = true
		return sshClient.Close()
	}
	defer func() {
		_ = closeSSH()
	}()

	serverRepo := server.NewRepository(db)
	serverSvc := server.NewService(
		serverRepo,
		sshClient,
		cfg.MonitorDefaultIntervalSec,
		cfg.ProbeTimeoutSec,
		logger,
	)
	serverSvc.SetConnectionInvalidator(sshClient)

	monitorRepo := monitor.NewRepository(db)
	monitorSvc := monitor.NewService(
		monitorRepo,
		serverRepo,
		sshClient,
		monitor.Options{
			SampleTimeout: time.Duration(cfg.ProbeTimeoutSec) * time.Second,
			RetentionDays: cfg.MonitorRetentionDays,
			Logger:        logger,
		},
	)

	workloads := systemd.New(db, cfg, serverRepo, sshClient, logger)
	if err := workloads.Start(ctx); err != nil {
		return fmt.Errorf("initialize workloads: %w", err)
	}
	stopTasks := func() error {
		stopCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return workloads.Tasks.Stop(stopCtx)
	}
	defer stopTasks()
	handler := api.NewRouter(cfg.MasterKey, logger, func(mux *http.ServeMux) {
		api.RegisterServerRoutes(mux, serverSvc)
		api.RegisterMetricsRoutes(mux, monitorSvc)
		api.RegisterSystemdRoutes(mux, workloads)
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

	bgCtx, bgCancel := context.WithCancel(context.Background())
	refreshDone := make(chan struct{})
	go func() { defer close(refreshDone); workloads.RunRefresh(bgCtx) }()
	monitorDone := make(chan struct{})
	monitorStopped := false
	stopMonitor := func() {
		if monitorStopped {
			return
		}
		monitorStopped = true
		bgCancel()
		<-monitorDone
		<-refreshDone
	}
	go func() {
		defer close(monitorDone)
		monitorSvc.Run(bgCtx)
	}()
	defer stopMonitor()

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
		workloads.Tasks.Pause()
		if err != nil {
			runErr = fmt.Errorf("http server stopped unexpectedly: %w", err)
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		if shutdownErr := srv.Shutdown(shutdownCtx); shutdownErr != nil {
			_ = srv.Close()
		}
		cancel()
	case <-ctx.Done():
		workloads.Tasks.Pause()
		logger.Info("shutdown signal received, stopping http server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		shutdownErr := srv.Shutdown(shutdownCtx)
		cancel()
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

	logger.Info("stopping background monitor scheduler")
	stopMonitor()
	if err := stopTasks(); err != nil && runErr == nil {
		runErr = fmt.Errorf("stop workload workers: %w", err)
	}

	if err := closeSSH(); err != nil {
		if runErr == nil {
			runErr = fmt.Errorf("close ssh client: %w", err)
		} else {
			logger.Error("failed to close ssh client during shutdown", slog.Any("error", err))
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
