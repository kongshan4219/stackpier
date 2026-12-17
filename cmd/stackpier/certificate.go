package main

import (
	"context"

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
	return config.ValidateCertificateLayout(cfg)
}
