package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

// Record contains displayable provenance. Sensitive credentials and script
// output are never stored in this struct or the journal.
type Record struct {
	ID                   string     `json:"id"`
	AttemptID            string     `json:"attempt_id,omitempty"`
	SourceKind           string     `json:"source_kind"`
	WorkloadID           string     `json:"workload_id,omitempty"`
	WorkloadName         string     `json:"workload_name,omitempty"`
	ServerID             string     `json:"server_id,omitempty"`
	ServerName           string     `json:"server_name,omitempty"`
	TemplateID           string     `json:"template_id"`
	TemplateName         string     `json:"template_name,omitempty"`
	PlanID               string     `json:"plan_id,omitempty"`
	BatchID              string     `json:"batch_id,omitempty"`
	ManifestDigest       string     `json:"manifest_digest"`
	ArchiveDigest        string     `json:"archive_digest,omitempty"`
	Status               string     `json:"status"`
	Version              int64      `json:"version"`
	DeployedRevision     int64      `json:"deployed_revision,omitempty"`
	Revision             int        `json:"revision"`
	SizeBytes            int64      `json:"size_bytes"`
	EntryCount           int        `json:"entry_count"`
	SourceVerified       bool       `json:"source_verified"`
	Protected            bool       `json:"protected"`
	DataAt               *time.Time `json:"data_at"`
	StartedAt            *time.Time `json:"started_at,omitempty"`
	SavedAt              time.Time  `json:"saved_at"`
	VerifiedAt           *time.Time `json:"verified_at"`
	Verification         string     `json:"verification,omitempty"`
	BusinessVerifiedAt   *time.Time `json:"business_verified_at,omitempty"`
	ExternalDependencies []string   `json:"external_dependencies,omitempty"`
	Compression          string     `json:"compression,omitempty"`
	RecoveryPoint        string     `json:"recovery_point,omitempty"`
	StorageMode          string     `json:"storage_mode,omitempty"`
	DualSyncStatus       string     `json:"dual_sync_status,omitempty"`
	CleanupState         string     `json:"cleanup_state,omitempty"`
	Objects              []Object   `json:"objects,omitempty"`
}

type Object struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"`
	StoreID         string   `json:"store_id"`
	DestinationID   string   `json:"destination_id,omitempty"`
	ParentID        string   `json:"parent_id,omitempty"`
	RuleID          string   `json:"rule_id,omitempty"`
	Status          string   `json:"status"`
	Digest          string   `json:"digest"`
	SizeBytes       int64    `json:"size_bytes"`
	BackupIDs       []string `json:"backup_ids"`
	Layout          string   `json:"layout,omitempty"`
	Compression     string   `json:"compression,omitempty"`
	StorageTier     string   `json:"storage_tier,omitempty"`
	RecoveryPoint   string   `json:"recovery_point,omitempty"`
	MemberSizeBytes int64    `json:"member_size_bytes,omitempty"`
	MemberSHA256    string   `json:"member_sha256,omitempty"`
	Path            string   `json:"-"`
}

type ObjectMember struct {
	BackupID         string `json:"backup_id"`
	WorkloadID       string `json:"workload_id,omitempty"`
	WorkloadName     string `json:"workload_name,omitempty"`
	TemplateID       string `json:"template_id,omitempty"`
	TemplateVersion  int64  `json:"template_version,omitempty"`
	DeployedRevision int64  `json:"deployed_revision,omitempty"`
	Compression      string `json:"compression,omitempty"`
	ArchiveSize      int64  `json:"archive_size,omitempty"`
	ArchiveSHA256    string `json:"archive_sha256,omitempty"`
	ManifestDigest   string `json:"manifest_digest"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	EntryCount       int    `json:"entry_count,omitempty"`
}

type ObjectDetail struct {
	Object
	ArchiveID     string         `json:"archive_id,omitempty"`
	PlanID        string         `json:"plan_id,omitempty"`
	BatchID       string         `json:"batch_id,omitempty"`
	FormatVersion int            `json:"format_version,omitempty"`
	Members       []ObjectMember `json:"members"`
}

type Entry struct {
	Path   string `json:"path"`
	Type   string `json:"type"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size"`
	Mode   uint32 `json:"mode,omitempty"`
}

type manifest struct {
	FormatVersion int     `json:"format_version"`
	StoreID       string  `json:"store_id"`
	Record        Record  `json:"record"`
	Entries       []Entry `json:"entries"`
}

func libraryDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func invalidLibrary(field string) error {
	return apperr.New(400, apperr.CodeValidationError, "备份请求字段不合法", map[string]any{"field": field})
}

func missingLibrary() error {
	return apperr.New(404, apperr.CodeNotFound, "备份资源不存在", nil)
}

func conflictLibrary(reason string) error {
	return apperr.New(409, apperr.CodeConflict, "请刷新并核对备份状态", map[string]any{"reason": reason})
}

func unavailableLibrary(reason string) error {
	return apperr.New(503, "BACKUP_UNAVAILABLE", "请检查备份库、挂载和可用空间", map[string]any{"reason": reason})
}

func incompatibleLibrary(reason string) error {
	return apperr.New(422, "BACKUP_INCOMPATIBLE", "备份与目标不兼容", map[string]any{"reason": reason})
}

func libraryReason(err error) string {
	var app *apperr.AppError
	if errors.As(err, &app) {
		details, _ := app.Details.(map[string]any)
		if s, _ := details["reason"].(string); s != "" {
			return s
		}
		if app.Status == 400 {
			return "invalid_input"
		}
	}
	return "store_unavailable"
}

func safeLibraryPath(name string) bool {
	if !fs.ValidPath(name) || name == "." || len(name) > 4096 || !filepath.IsLocal(name) || strings.Count(name, "/") >= 64 || strings.ContainsAny(name, "\\:") || strings.IndexFunc(name, unicode.IsControl) >= 0 || !utf8.ValidString(name) {
		return false
	}
	for _, component := range strings.Split(name, "/") {
		if len(component) > 255 || strings.TrimRight(component, " .") != component {
			return false
		}
		base, _, _ := strings.Cut(strings.ToLower(component), ".")
		if base == "con" || base == "nul" || base == "prn" || base == "aux" || len(base) == 4 && (strings.HasPrefix(base, "com") || strings.HasPrefix(base, "lpt")) && base[3] >= '0' && base[3] <= '9' {
			return false
		}
	}
	return true
}

func validateEntries(entries []Entry, maxBytes int64, maxEntries int, declared bool) (int64, error) {
	if len(entries) == 0 {
		return 0, invalidLibrary("entries")
	}
	if len(entries) > maxEntries {
		return 0, apperr.New(413, apperr.CodePayloadTooLarge, "备份文件数超过限制", nil)
	}
	seen := make(map[string]string, len(entries))
	var total int64
	for _, e := range entries {
		key := strings.ToLower(e.Path)
		if !safeLibraryPath(e.Path) || seen[key] != "" || e.Mode&^0777 != 0 {
			return 0, invalidLibrary("entries.path")
		}
		seen[key] = e.Type
		switch e.Type {
		case "file":
			if e.Size < 0 {
				return 0, invalidLibrary("entries.size")
			}
			if e.Size > maxBytes-total {
				return 0, apperr.New(413, apperr.CodePayloadTooLarge, "备份文件大小超过限制", nil)
			}
			total += e.Size
			if !declared || e.SHA256 != "" {
				if _, err := hex.DecodeString(e.SHA256); err != nil || len(e.SHA256) != 64 || strings.ToLower(e.SHA256) != e.SHA256 {
					return 0, invalidLibrary("entries.sha256")
				}
			}
		case "directory":
			if e.SHA256 != "" || e.Size != 0 {
				return 0, invalidLibrary("entries.size")
			}
		default:
			return 0, invalidLibrary("entries.type")
		}
	}
	for key := range seen {
		for parent := path.Dir(key); parent != "."; parent = path.Dir(parent) {
			if seen[parent] == "file" {
				return 0, invalidLibrary("entries.path")
			}
		}
	}
	return total, nil
}
