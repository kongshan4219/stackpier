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
	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/certificate"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	certsync "github.com/kongshan4219/stackpier/internal/certificate/sync"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/cloudflare"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/dns"
	"github.com/kongshan4219/stackpier/internal/monitor"
	remotessh "github.com/kongshan4219/stackpier/internal/remote/ssh"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/systemd"
	"github.com/kongshan4219/stackpier/internal/task"
	"github.com/kongshan4219/stackpier/internal/updater"
	"github.com/kongshan4219/stackpier/internal/webui"
)

const (
	readHeaderTimeout = 10 * time.Second
	shutdownTimeout   = 5 * time.Second
	dataDirPerm       = 0o700
)

type runOptions struct {
	certificateOptions certificate.Options
	certSyncOptions    certsync.Options
	configPath         string
	listenAddrOverride string
	onListen           func(addr string)
	listen             func(network, address string) (net.Listener, error)
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if handled, err := updater.Dispatch(os.Args); handled {
		if err != nil {
			logger.Error("StackPier 安装或更新失败", "error", err)
			os.Exit(1)
		}
		return
	}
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

// runResources has a single owner. Release dependencies in reverse acquisition
// order, including on partial startup: SSH, then SQLite, then the storage locks.
type runResource struct {
	name  string
	close func() error
}

type runResources []runResource

func (rs runResources) close() error {
	var result error
	for i := len(rs) - 1; i >= 0; i-- {
		if err := rs[i].close(); err != nil {
			result = errors.Join(result, fmt.Errorf("close %s: %w", rs[i].name, err))
		}
	}
	return result
}

func run(ctx context.Context, opts runOptions, logger *slog.Logger) (runErr error) {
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

	if config.MasterKeyTooShort(cfg.MasterKey) {
		logger.Warn("short master_key: rotate the access key in system settings", slog.Int("min_characters", config.MinMasterKeyLength))
	}
	if created {
		logger.Info("auto-created default config file", slog.String("config_path", opts.configPath))
	}
	logger.Info(
		"loaded configuration",
		slog.String("config_path", opts.configPath),
		slog.String("summary", cfg.RedactedString()),
	)

	if err := certificateLayout(cfg); err != nil {
		return err
	}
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
	var owned runResources
	defer func() {
		if err := owned.close(); err != nil {
			runErr = errors.Join(runErr, err)
		}
		if runErr == nil {
			logger.Info("stackpier stopped gracefully")
		}
	}()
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
		owned = append(owned, runResource{"storage lock " + name, lock.Unlock})
	}

	db, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	owned = append(owned, runResource{"store", db.Close})

	// The installer rolls back platform data independently of template storage.
	// Clear the flag first. A crash before marker removal repeats this safely.
	restored := filepath.Join(cfg.DataDir, ".stackpier-restored")
	verifyRestore := false
	if _, statErr := os.Lstat(restored); statErr == nil {
		if err = certificate.PauseRestored(ctx, db, cfg.DataDir); err != nil {
			return fmt.Errorf("verify restored certificate storage: %w", err)
		}
		if err = backup.PauseRestoredPlans(ctx, db); err != nil {
			return fmt.Errorf("pause restored backup plans: %w", err)
		}
		if id, e := cfg.BackupStoreID(); e != nil {
			return fmt.Errorf("read backup store marker: %w", e)
		} else if id != "" {
			if _, err = db.ExecContext(ctx, "UPDATE backup_stores SET status='needs_review' WHERE id=?", id); err != nil {
				return fmt.Errorf("pause restored backup store: %w", err)
			}
		}
		if _, err = db.ExecContext(ctx, "UPDATE project_templates SET deployment_relations_verified=0"); err != nil {
			return fmt.Errorf("invalidate restored template relations: %w", err)
		}
		if err = os.Remove(restored); err != nil {
			return fmt.Errorf("consume database restore marker: %w", err)
		}
		verifyRestore = true
	} else if !os.IsNotExist(statErr) {
		return statErr
	}

	synced, err := store.SyncMasterKey(ctx, db, cfg.MasterKey)
	if err != nil {
		return fmt.Errorf("sync master_key: %w", err)
	}
	logger.Info("synced master_key with store", slog.Bool("updated", synced))

	sshClient := remotessh.NewClient()
	owned = append(owned, runResource{"ssh client", sshClient.Close})

	serverRepo := server.NewRepository(db)
	serverSvc := server.NewService(
		serverRepo,
		sshClient,
		cfg.MonitorDefaultIntervalSec,
		cfg.ProbeTimeoutSec,
		logger,
	)
	if err := serverSvc.ConfigureFileStaging(filepath.Join(cfg.DataDir, ".file-staging")); err != nil {
		return fmt.Errorf("initialize file staging receipts: %w", err)
	}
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
	serverSvc.FileOwners = func(ctx context.Context, id string, version int64) ([]string, error) {
		chain, err := workloads.Projects.Chain(ctx, id, version, version)
		if err != nil || len(chain) != 1 {
			return nil, err
		}
		names := make([]string, 0, len(chain[0].Entries))
		for _, entry := range chain[0].Entries {
			names = append(names, entry.Path)
		}
		return names, nil
	}
	library, libraryErr := backup.OpenLibrary(ctx, db, cfg)
	if libraryErr != nil {
		logger.Warn("业务备份库不可用，请在备份管理中核对存储")
	}
	owned = append(owned, runResource{"backup library", library.Close})
	library.SetTemplates(workloads.Projects)
	workloads.Operations.SetBackupLibrary(library)
	backups := backup.NewController(db, library, cfg, workloads.Operations)
	updates := api.NewSystemUpdates(db, filepath.Dir(opts.configPath))
	systemSettings := api.NewSystemSettings(opts.configPath, cfg, updates, logger)
	if library != nil {
		library.SetConfigUpdater(systemSettings.UpdateProgrammatic)
	}
	backups.EnterBackup = updates.EnterBackup
	certOpts := certificateOptions(cfg, opts.certificateOptions)
	certOpts.Enter = updates.EnterBackup
	if certOpts.Now == nil {
		certOpts.Now = clock.Now
	}
	if certOpts.Issuance.Now == nil {
		certOpts.Issuance.Now = certOpts.Now
	}
	if certOpts.Material == nil {
		certOpts.Material = material.New(db, cfg.DataDir)
	}
	if certOpts.Issuance.Credentials == nil {
		certOpts.Issuance.Credentials = cloudflare.NewCredentials(db, certOpts.Material, certOpts.Issuance.Transport, certOpts.Issuance.Now)
	}
	certificates := certificate.New(db, cfg.DataDir, certOpts)
	dnsSvc := dns.New(db, certOpts.Issuance.Credentials, dns.Options{Enter: updates.EnterBackup})
	syncOpts := opts.certSyncOptions
	if syncOpts.Now == nil {
		syncOpts.Now = certOpts.Now
	}
	if len(syncOpts.WebhookIDs) == 0 {
		syncOpts.WebhookIDs = certOpts.WebhookIDs
	}
	if syncOpts.Send == nil {
		syncOpts.Send = certOpts.Send
	}
	syncOpts.Enter = updates.EnterBackup
	certSync := certsync.New(db, certificates.Material(), serverRepo, workloads.Tasks, sshClient, syncOpts)
	workloads.Tasks.SetRunner(task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
		if exec.Task.Action == task.ActionCertificateSync {
			return certSync.RunTask(ctx, exec)
		}
		return workloads.Operations.Run(ctx, exec)
	}))
	initializeCertificates := func() {
		if err := certificates.Initialize(); err != nil {
			logger.Warn("证书密钥或存储不可用，请核实本机证书目录")
		}
	}
	if verifyRestore {
		workloads.Projects.SetRestoreCheck(workloads.Operations.VerifyRestoredInstance)
	}
	defer func() { runErr = errors.Join(runErr, workloads.Projects.Shutdown()) }()
	defer workloads.Deletions.Close()
	// Before the supervisor commits, serve its probes without ever moving a
	// template that an automatically restored older binary still needs.
	pending := filepath.Join(filepath.Dir(opts.configPath), ".pending-upgrade")
	_, markerErr := os.Lstat(pending)
	if markerErr != nil && !os.IsNotExist(markerErr) {
		return markerErr
	}
	staging := markerErr == nil
	ready := make(chan struct{})
	if staging {
		workloads.Projects.DeferMigration()
	} else {
		initializeCertificates()
		close(ready)
	}
	if err := workloads.Start(ctx); err != nil {
		return fmt.Errorf("initialize workloads: %w", err)
	}
	stopTasks := func() error {
		stopCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return workloads.Tasks.Stop(stopCtx)
	}
	defer stopTasks()
	handler := api.NewManagementRouter(db, cfg.MasterKey, logger, func(mux *http.ServeMux) {
		api.RegisterSystemSettingsRoutes(mux, systemSettings)
		api.RegisterCertificateRoutes(mux, certificates)
		api.RegisterCertificateSyncRoutes(mux, certSync)
		api.RegisterDNSRoutes(mux, dnsSvc)
		api.RegisterServerRoutes(mux, serverSvc)
		api.RegisterMetricsRoutes(mux, monitorSvc)
		api.RegisterSystemdRoutes(mux, workloads)
		api.RegisterBackupLibraryRoutes(mux, library)
		api.RegisterBackupWorkloadRoutes(mux, workloads, library)
		api.RegisterBackupPlanRoutes(mux, backups)
	}, updates)

	listenAddr := cfg.ListenAddr
	if opts.listenAddrOverride != "" {
		listenAddr = opts.listenAddrOverride
	}
	listen := opts.listen
	if listen == nil {
		listen = net.Listen
	}
	ln, err := listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listenAddr, err)
	}
	boundAddr := ln.Addr().String()

	bgCtx, bgCancel := context.WithCancel(context.Background())
	certDone := make(chan struct{})
	go func() {
		defer close(certDone)
		select {
		case <-ready:
			certificates.Run(bgCtx)
		case <-bgCtx.Done():
		}
	}()
	certSyncDone := make(chan struct{})
	go func() {
		defer close(certSyncDone)
		select {
		case <-ready:
			certSync.Run(bgCtx)
		case <-bgCtx.Done():
		}
	}()
	backupDone := make(chan struct{})
	go func() {
		defer close(backupDone)
		select {
		case <-ready:
			backups.Run(bgCtx)
		case <-bgCtx.Done():
		}
	}()
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		select {
		case <-ready:
			workloads.RunRefresh(bgCtx)
		case <-bgCtx.Done():
		}
	}()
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
		<-backupDone
		<-certSyncDone
		<-certDone
	}
	go func() {
		defer close(monitorDone)
		monitorSvc.Run(bgCtx)
	}()
	defer stopMonitor()

	srv := &http.Server{
		Handler: secureHTTP(webui.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-ready:
			default:
				if r.URL.Path != "/api/v1/health" && r.URL.Path != "/api/v1/auth/verify" {
					http.Error(w, "项目模板正在迁移，请稍后重试", http.StatusServiceUnavailable)
					return
				}
			}
			handler.ServeHTTP(w, r)
		}))),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       bodyReadTimeout,
		IdleTimeout:       2 * time.Minute,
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

	if staging {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if _, err = os.Lstat(pending); os.IsNotExist(err) {
				if err = workloads.Projects.CompleteMigration(ctx); err != nil {
					_ = srv.Close()
					return fmt.Errorf("迁移项目模板: %w", err)
				}
				initializeCertificates()
				close(ready)
				break
			}
			select {
			case <-ctx.Done():
			case <-ticker.C:
			case e := <-serveErrCh:
				return e
			}
		}
	}
	stopAdmission := func() {
		certificates.StopAdmission()
		certSync.StopAdmission()
		bgCancel()
		serverSvc.StopProbes()
		workloads.Tasks.Pause()
	}
	select {
	case err := <-serveErrCh:
		stopAdmission()
		if err != nil {
			runErr = fmt.Errorf("http server stopped unexpectedly: %w", err)
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		if shutdownErr := srv.Shutdown(shutdownCtx); shutdownErr != nil {
			_ = srv.Close()
			runErr = errors.Join(runErr, fmt.Errorf("shutdown http server: %w", shutdownErr))
		}
		cancel()
	case <-ctx.Done():
		stopAdmission()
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

	// Even after a forced HTTP close, wait for admitted probes and their
	// deferred writes before releasing SSH and the database.
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), shutdownTimeout)
	if err := serverSvc.Shutdown(drainCtx); err != nil {
		runErr = errors.Join(runErr, fmt.Errorf("drain probe writes: %w", err))
		if drainCtx.Err() != nil {
			// A wait timeout is not a join. Return the failure within budget,
			// but keep ownership until even a late producer's writer exits.
			go func(rs runResources) {
				if err := serverSvc.Shutdown(context.Background()); err != nil {
					logger.Error("probe drain failed after shutdown timeout", slog.Any("error", err))
				}
				if err := rs.close(); err != nil {
					logger.Error("resource cleanup failed after shutdown timeout", slog.Any("error", err))
				}
			}(owned)
			owned = nil
		}
	}
	cancelDrain()
	return runErr
}
