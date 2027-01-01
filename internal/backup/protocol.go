package backup

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

type Rule struct {
	ID             string    `json:"rule_id"`
	MemberIDs      []string  `json:"member_ids"`
	Compression    string    `json:"compression"`
	DestinationIDs []string  `json:"destination_ids"`
	Retention      Retention `json:"retention"`
}

type Retention struct {
	Mode  string `json:"mode"`
	Count int    `json:"count,omitempty"`
	Days  int    `json:"days,omitempty"`
}

type Source struct {
	RunAs           string   `json:"run_as"`
	ContainerAccess bool     `json:"container_access"`
	RequiresRunning bool     `json:"requires_running"`
	EnvNames        []string `json:"env_names"`
	WorkloadID      string   `json:"workload_id"`
	ServerID        string   `json:"server_id"`
	TemplateID      string   `json:"template_id"`
	WorkloadName    string   `json:"workload_name"`
	ServerName      string   `json:"server_name"`
	TemplateName    string   `json:"template_name"`
	ApprovalDigest  string   `json:"approval_digest"`
	Version         int64    `json:"version"`
	Revision        int      `json:"revision"`
	TimeoutSec        int      `json:"timeout_sec"`
	MaxBytes          int64    `json:"max_bytes"`
	Compression       string   `json:"compression,omitempty"`
	CacheEnabled      bool     `json:"cache_enabled,omitempty"`
	CacheRoot         string   `json:"cache_root,omitempty"`
	LocalStream       bool     `json:"local_stream,omitempty"`
	ExportTimeoutSec  int      `json:"export_timeout_sec,omitempty"`
	ArchiveTimeoutSec int      `json:"archive_timeout_sec,omitempty"`
}

type Run struct {
	Source    Source `json:"source"`
	PlanID    string `json:"plan_id"`
	BatchID   string `json:"batch_id"`
	ItemID    string `json:"item_id"`
	AttemptID string `json:"attempt_id"`
}

type keyContext struct{}

func WithRequestKey(ctx context.Context, k string) context.Context {
	return context.WithValue(ctx, keyContext{}, k)
}

func RequestKey(ctx context.Context) string { k, _ := ctx.Value(keyContext{}).(string); return k }

var confirmationSecret = rand.Text()

func signScope(action string, scope any, expiry string) string {
	body, err := json.Marshal([]any{action, expiry, scope})
	if err != nil {
		return ""
	}
	m := hmac.New(sha256.New, []byte(confirmationSecret))
	m.Write(body)
	return expiry + "." + hex.EncodeToString(m.Sum(nil))
}

func Preview(action string, scope any, blockers, warnings []map[string]any) map[string]any {
	if blockers == nil {
		blockers = []map[string]any{}
	}
	if warnings == nil {
		warnings = []map[string]any{}
	}
	expiry := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)
	p := map[string]any{"scope": scope, "expires_at": expiry, "blockers": blockers, "warnings": warnings}
	if len(blockers) == 0 {
		p["confirm_token"] = signScope(action, scope, strconv.FormatInt(expiry.Unix(), 10))
	}
	return p
}

func Confirm(action string, scope any, token string) error {
	exp, _, ok := strings.Cut(token, ".")
	if !ok {
		return apperr.New(400, apperr.CodeValidationError, "请先预览", map[string]any{"field": "confirm_token"})
	}
	n, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || time.Now().Unix() >= n || !hmac.Equal([]byte(signScope(action, scope, exp)), []byte(token)) {
		return apperr.New(409, apperr.CodeConflict, "预览已失效，请重新核对范围", map[string]any{"reason": "preview_stale"})
	}
	return nil
}
