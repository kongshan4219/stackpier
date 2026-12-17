// Package certificate coordinates local certificate operations, independently of
// workload tasks. The exported views deliberately exclude all recovery inputs.
package certificate

import (
	"time"

	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
)

type Settings struct {
	Revision            int      `json:"revision"`
	CheckTime           string   `json:"check_time"`
	WebhookIDs          []string `json:"webhook_ids"`
	AvailableWebhookIDs []string `json:"available_webhook_ids"`
	PublishSupported    bool     `json:"publish_supported"`
	Reason              string   `json:"reason"`
}

type Summary struct {
	Total          int `json:"total"`
	Expiring       int `json:"expiring"`
	Expired        int `json:"expired"`
	NeedsAttention int `json:"needs_attention"`
}

type Definition struct {
	ID                  string             `json:"id"`
	Name                string             `json:"name"`
	Revision            int                `json:"revision"`
	DirectoryName       string             `json:"directory_name"`
	Source              string             `json:"source"`
	PrimaryDomain       string             `json:"primary_domain"`
	AdditionalDomains   []string           `json:"additional_domains"`
	KeyAlgorithm        string             `json:"key_algorithm"`
	AccountID           *string            `json:"account_id"`
	DefaultCredentialID *string            `json:"default_credential_id"`
	DNSBindings         []issuance.Binding `json:"dns_bindings"`
	AutoRenew           bool               `json:"auto_renew"`
	RenewBeforeDays     int                `json:"renew_before_days"`
}

type Certificate struct {
	Definition
	CurrentVersionID *string           `json:"current_version_id"`
	NotAfter         *time.Time        `json:"not_after"`
	Validity         string            `json:"validity"`
	DirectoryState   string            `json:"directory_state"`
	RenewalState     string            `json:"renewal_state"`
	CleanupState     string            `json:"cleanup_state"`
	LastRunID        *string           `json:"last_run_id"`
	NeedsAttention   bool              `json:"needs_attention"`
	Paths            material.Paths    `json:"paths"`
	CurrentVersion   *material.Version `json:"current_version"`
	NextCheckAt      *time.Time        `json:"next_check_at"`
	RenewAt          *time.Time        `json:"renew_at"`
	LastRun          *Run              `json:"last_run"`
	Reason           string            `json:"reason"`
}

type Stage struct {
	Domain string `json:"domain,omitempty"`
	Stage  string `json:"stage"`
	Status string `json:"status"`
}

type Run struct {
	ID                string     `json:"id"`
	Revision          int        `json:"revision"`
	Action            string     `json:"action"`
	Trigger           string     `json:"trigger"`
	Status            string     `json:"status"`
	Stage             string     `json:"stage"`
	CertificateID     *string    `json:"certificate_id"`
	AccountID         *string    `json:"account_id"`
	ParentRunID       *string    `json:"parent_run_id"`
	BeforeVersionID   *string    `json:"before_version_id"`
	AfterVersionID    *string    `json:"after_version_id"`
	StartedAt         *time.Time `json:"started_at"`
	EndedAt           *time.Time `json:"ended_at"`
	NextRetryAt       *time.Time `json:"next_retry_at"`
	Reason            string     `json:"reason"`
	RetryableStages   []string   `json:"retryable_stages"`
	Stages            []Stage    `json:"stages"`
	CleanupState      string     `json:"cleanup_state"`
	NotificationState string     `json:"notification_state"`
}

type Scope struct {
	Definition
	Environment      string             `json:"environment,omitempty"`
	Paths            material.Paths     `json:"paths"`
	CurrentVersion   *material.Version  `json:"current_version"`
	Candidate        *material.Version  `json:"candidate,omitempty"`
	Versions         []material.Version `json:"versions,omitempty"`
	PendingMaterials bool               `json:"pending_materials"`
	DirectoryState   string             `json:"directory_state"`
	SyncTargetIDs    []string           `json:"sync_target_ids,omitempty"`
}

type Preview struct {
	Scope        Scope     `json:"scope"`
	Warnings     []string  `json:"warnings"`
	Blockers     []string  `json:"blockers"`
	ExpiresAt    time.Time `json:"expires_at"`
	ConfirmToken string    `json:"confirm_token,omitempty"`
}

type Request struct {
	Status     int     `json:"status"`
	ResourceID *string `json:"resource_id"`
	RunID      *string `json:"run_id"`
}

type BindingInput struct {
	ZoneID       string `json:"zone_id"`
	CredentialID string `json:"credential_id"`
}

type Input struct {
	Name                 *string         `json:"name,omitempty"`
	PrimaryDomain        *string         `json:"primary_domain,omitempty"`
	AdditionalDomains    *[]string       `json:"additional_domains,omitempty"`
	DirectoryName        *string         `json:"directory_name,omitempty"`
	KeyAlgorithm         *string         `json:"key_algorithm,omitempty"`
	AccountID            *string         `json:"account_id,omitempty"`
	DefaultCredentialID  *string         `json:"default_credential_id,omitempty"`
	DNSBindings          *[]BindingInput `json:"dns_bindings,omitempty"`
	AutoRenew            *bool           `json:"auto_renew,omitempty"`
	RenewBeforeDays      *int            `json:"renew_before_days,omitempty"`
	Revision             int             `json:"revision,omitempty"`
	ConfirmToken         string          `json:"confirm_token,omitempty"`
	ConfirmDirectoryName string          `json:"confirm_directory_name,omitempty"`
	VersionID            string          `json:"version_id,omitempty"`
	Stage                string          `json:"stage,omitempty"`
	material.Input
}
