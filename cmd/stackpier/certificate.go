package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/certificate"
	"github.com/kongshan4219/stackpier/internal/config"
)

func certificateOptions(cfg config.Config, opts certificate.Options) certificate.Options {
	opts.Concurrency = cfg.TaskMaxConcurrency
	for _, h := range cfg.BackupWebhooks {
		opts.WebhookIDs = append(opts.WebhookIDs, h.ID)
	}
	if opts.Send == nil {
		opts.Send = func(ctx context.Context, destination, body string) string {
			for _, h := range cfg.BackupWebhooks {
				if h.ID == destination {
					return backup.SendWebhook(ctx, h, body)
				}
			}
			return "webhook_missing"
		}
	}
	return opts
}

// Check both configured paths and existing parent directories before any
// service may create a template, credential, or database in private storage.
func certificateLayout(cfg config.Config) error {
	paths := []string{cfg.ArtifactDir, cfg.DBPath, cfg.WorkloadBackupDir}
	for _, dest := range cfg.BackupDestinations {
		paths = append(paths, dest.Path)
	}
	for _, h := range cfg.BackupWebhooks {
		if h.CredentialFile != "" {
			paths = append(paths, h.CredentialFile)
		}
	}
	contains := func(base, path string) bool {
		rel, e := filepath.Rel(base, path)
		return e == nil && (rel == "." || filepath.IsLocal(rel))
	}
	resolve := func(path string) string {
		for dir := path; ; dir = filepath.Dir(dir) {
			if real, e := filepath.EvalSymlinks(dir); e == nil {
				suffix, _ := filepath.Rel(dir, path)
				return filepath.Join(real, suffix)
			} else if filepath.Dir(dir) == dir || !os.IsNotExist(e) {
				return path
			}
		}
	}
	for _, resource := range paths {
		for _, name := range []string{"cert", ".certificate.key"} {
			protected := filepath.Join(cfg.DataDir, name)
			if contains(protected, resource) || contains(resource, protected) || contains(resolve(protected), resolve(resource)) || contains(resolve(resource), resolve(protected)) {
				return errors.New("certificate storage must be isolated from templates, databases and backups")
			}
		}
	}
	return nil
}
