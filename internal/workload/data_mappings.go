package workload

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
)

// Data mapping kinds, target states, reference states, delete results, and task sync states
// defined in docs/spec/data-model-spec.md §3.5.3 & §4.4 and docs/spec/api-protocol-spec.md §4.2.2.
const (
	MappingKindFile      = "file"
	MappingKindDirectory = "directory"

	MappingSyncStateConfiguredOnly = "configured_only"
	MappingSyncStateSynced         = "synced"
	MappingSyncStateUnknown        = "unknown"

	MappingRefStateReferenced   = "referenced"
	MappingRefStateUnreferenced = "unreferenced"
	MappingRefStateDetached     = "detached"

	MappingDeleteResultDeleted  = "deleted"
	MappingDeleteResultAbsent   = "absent"
	MappingDeleteResultConflict = "conflict"
	MappingDeleteResultUnknown  = "unknown"
	MappingDeleteResultFailed   = "failed"
)

// DataMappings configures optional deploy-time file and directory sync entries
// using POSIX "<local_source>:<remote_relative_target>" strings.
type DataMappings struct {
	File      []string `json:"file,omitempty"`
	Directory []string `json:"directory,omitempty"`
}

// IsEmpty reports whether no file or directory mappings are configured.
func (m DataMappings) IsEmpty() bool {
	return len(m.File) == 0 && len(m.Directory) == 0
}

// Clone returns a deep copy of DataMappings.
func (m DataMappings) Clone() DataMappings {
	out := DataMappings{}
	if len(m.File) > 0 {
		out.File = append([]string(nil), m.File...)
	}
	if len(m.Directory) > 0 {
		out.Directory = append([]string(nil), m.Directory...)
	}
	return out
}

// MarshalCanonicalJSON serializes DataMappings as '{}' when empty, or canonical JSON with non-empty arrays.
func (m DataMappings) MarshalCanonicalJSON() (string, error) {
	norm := DataMappings{}
	if len(m.File) > 0 {
		norm.File = append([]string(nil), m.File...)
	}
	if len(m.Directory) > 0 {
		norm.Directory = append([]string(nil), m.Directory...)
	}
	if norm.IsEmpty() {
		return "{}", nil
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ParsedMappingEntry is a validated, resolved single data mapping entry.
type ParsedMappingEntry struct {
	Seq           int    `json:"seq"`
	Kind          string `json:"kind"`
	RawMapping    string `json:"raw_mapping"`
	LocalSource   string `json:"local_source"`
	RemoteRelPath string `json:"remote_rel_path"`
	RemoteAbsPath string `json:"remote_abs_path"`
}

type rawDataMappings struct {
	File      []json.RawMessage `json:"file"`
	Directory []json.RawMessage `json:"directory"`
}

func decodeStrictDataMappingsJSON(raw json.RawMessage, fieldPath string) (DataMappings, error) {
	var rawDM rawDataMappings
	if _, err := decodeStrictObjectNoNull(raw, fieldPath, &rawDM); err != nil {
		return DataMappings{}, err
	}
	files, err := decodeStrictStringSliceJSON(rawDM.File, joinFieldPath(fieldPath, "file"))
	if err != nil {
		return DataMappings{}, err
	}
	dirs, err := decodeStrictStringSliceJSON(rawDM.Directory, joinFieldPath(fieldPath, "directory"))
	if err != nil {
		return DataMappings{}, err
	}
	return DataMappings{
		File:      files,
		Directory: dirs,
	}, nil
}

func decodeStrictStringSliceJSON(rawElems []json.RawMessage, fieldPath string) ([]string, error) {
	if len(rawElems) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(rawElems))
	for i, elem := range rawElems {
		trimmed := bytes.TrimSpace(elem)
		elemField := fmt.Sprintf("%s[%d]", fieldPath, i)
		if bytes.Equal(trimmed, []byte("null")) {
			return nil, validationError(elemField, "null_value", fmt.Sprintf("%s must not be null", elemField))
		}
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, validationError(elemField, "invalid_type", fmt.Sprintf("%s must be a string", elemField))
		}
		out = append(out, s)
	}
	return out, nil
}

// ParseAndValidateDataMappings validates syntax, intra-batch overlaps, and managed artifact
// collisions for data mappings belonging to a workload.
func ParseAndValidateDataMappings(
	dm DataMappings,
	workloadType string,
	specJSON json.RawMessage,
	managedRoot string,
	slug string,
) (DataMappings, []ParsedMappingEntry, error) {
	norm := DataMappings{}
	if len(dm.File) > 0 {
		norm.File = append([]string(nil), dm.File...)
	}
	if len(dm.Directory) > 0 {
		norm.Directory = append([]string(nil), dm.Directory...)
	}
	if norm.IsEmpty() {
		return norm, nil, nil
	}

	workloadDir := WorkloadDir(managedRoot, slug)
	managedRelPaths, err := managedArtifactRelPaths(workloadType, specJSON)
	if err != nil {
		return DataMappings{}, nil, err
	}

	entries := make([]ParsedMappingEntry, 0, len(norm.File)+len(norm.Directory))
	addList := func(kind string, fieldName string, items []string) error {
		for i, raw := range items {
			field := fmt.Sprintf("data_mappings.%s[%d]", fieldName, i)
			entry, err := parseSingleMappingEntry(len(entries), kind, raw, workloadDir, field)
			if err != nil {
				return err
			}
			if err := checkManagedArtifactCollision(entry, managedRelPaths, field); err != nil {
				return err
			}
			entries = append(entries, entry)
		}
		return nil
	}

	if err := addList(MappingKindFile, "file", norm.File); err != nil {
		return DataMappings{}, nil, err
	}
	if err := addList(MappingKindDirectory, "directory", norm.Directory); err != nil {
		return DataMappings{}, nil, err
	}

	for i := 0; i < len(entries); i++ {
		for j := i + 1; j < len(entries); j++ {
			if PathsOverlap(entries[i].RemoteAbsPath, entries[j].RemoteAbsPath) {
				conflictPaths := []string{entries[i].RemoteAbsPath}
				if entries[j].RemoteAbsPath != entries[i].RemoteAbsPath {
					conflictPaths = append(conflictPaths, entries[j].RemoteAbsPath)
				}
				return DataMappings{}, nil, apperr.New(
					http.StatusBadRequest,
					apperr.CodeValidationError,
					fmt.Sprintf("data_mappings targets %q and %q overlap", entries[i].RemoteAbsPath, entries[j].RemoteAbsPath),
					map[string]any{
						"field":  "data_mappings",
						"reason": "path_conflict",
						"paths":  conflictPaths,
					},
				)
			}
		}
	}

	return norm, entries, nil
}

func parseSingleMappingEntry(seq int, kind, raw, workloadDir, field string) (ParsedMappingEntry, error) {
	if raw == "" {
		return ParsedMappingEntry{}, validationError(field, "required", field+" must not be empty")
	}
	if containsControlChar(raw) {
		return ParsedMappingEntry{}, validationError(field, "invalid_characters", field+" must not contain control characters or newlines")
	}
	if strings.ContainsRune(raw, '\\') {
		return ParsedMappingEntry{}, validationError(field, "invalid_characters", field+" must use POSIX '/' path separators without backslashes")
	}
	if strings.Count(raw, ":") != 1 {
		return ParsedMappingEntry{}, validationError(field, "invalid_format", field+" must contain exactly one ':' separating local source and remote target")
	}

	src, dst, _ := strings.Cut(raw, ":")
	if src == "" {
		return ParsedMappingEntry{}, validationError(field, "invalid_source", field+" local source path must not be empty")
	}
	if dst == "" {
		return ParsedMappingEntry{}, validationError(field, "invalid_target", field+" remote target path must not be empty")
	}

	if err := validateMappingLocalSource(src, field); err != nil {
		return ParsedMappingEntry{}, err
	}
	if err := validateMappingRemoteTarget(dst, field); err != nil {
		return ParsedMappingEntry{}, err
	}

	absTarget := path.Join(workloadDir, dst)
	return ParsedMappingEntry{
		Seq:           seq,
		Kind:          kind,
		RawMapping:    raw,
		LocalSource:   src,
		RemoteRelPath: dst,
		RemoteAbsPath: absTarget,
	}, nil
}

func validateMappingLocalSource(src, field string) error {
	rest := src
	if strings.HasPrefix(src, "/") {
		rest = src[1:]
		if rest == "" {
			return validationError(field, "invalid_source", field+" local source path must not be root '/'")
		}
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == "" {
			return validationError(field, "invalid_source", field+" local source path must not contain empty path segments or trailing '/'")
		}
		if seg == "." || seg == ".." {
			return validationError(field, "path_traversal", field+" local source path must not contain '.' or '..' segments")
		}
	}
	return nil
}

func validateMappingRemoteTarget(dst, field string) error {
	if strings.HasPrefix(dst, "/") {
		return validationError(field, "must_be_relative", field+" remote target path must be relative to workload directory (cannot start with '/')")
	}
	for _, seg := range strings.Split(dst, "/") {
		if seg == "" {
			return validationError(field, "invalid_target", field+" remote target path must not contain empty path segments or trailing '/'")
		}
		if seg == "." || seg == ".." {
			return validationError(field, "path_traversal", field+" remote target path must not contain '.' or '..' segments")
		}
	}
	return nil
}

func managedArtifactRelPaths(workloadType string, specJSON json.RawMessage) ([]string, error) {
	managed := []string{".env"}
	switch workloadType {
	case TypeBinary:
		managed = append(managed, "current", "releases")
		if len(bytes.TrimSpace(specJSON)) > 0 {
			spec, err := DecodeBinarySpec(specJSON)
			if err != nil {
				return nil, err
			}
			for _, cf := range spec.ConfigFiles {
				managed = append(managed, cf.Path)
			}
		}
	case TypeDockerCompose:
		managed = append(managed, "compose.yaml")
	case TypeSystemdTimer:
		managed = append(managed, "run.sh")
	}
	return managed, nil
}

func checkManagedArtifactCollision(entry ParsedMappingEntry, managedRelPaths []string, field string) error {
	firstSeg, _, _ := strings.Cut(entry.RemoteRelPath, "/")
	if strings.HasPrefix(firstSeg, ".stackpier.") {
		return apperr.New(
			http.StatusBadRequest,
			apperr.CodeValidationError,
			fmt.Sprintf("data_mappings target %q collides with reserved StackPier private files", entry.RemoteAbsPath),
			map[string]any{
				"field":  field,
				"reason": "managed_path_conflict",
				"paths":  []string{entry.RemoteAbsPath},
			},
		)
	}
	for _, managedRel := range managedRelPaths {
		if PathsOverlap(entry.RemoteRelPath, managedRel) {
			return apperr.New(
				http.StatusBadRequest,
				apperr.CodeValidationError,
				fmt.Sprintf("data_mappings target %q conflicts with managed artifact %q", entry.RemoteAbsPath, managedRel),
				map[string]any{
					"field":  field,
					"reason": "managed_path_conflict",
					"paths":  []string{entry.RemoteAbsPath},
				},
			)
		}
	}
	return nil
}

// PathsOverlap reports whether two canonical slash-separated paths are identical or
// have an ancestor/descendant relationship.
func PathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

type rowsQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func checkNamespaceMappingResiduals(ctx context.Context, db rowsQuerier, serverID, workloadDir string) error {
	rows, err := db.QueryContext(ctx, `
		SELECT target_path
		FROM workload_mapping_targets
		WHERE server_id = ?
		  AND sync_state IN (?, ?)
		  AND last_delete_result NOT IN (?, ?)
		ORDER BY target_path ASC`,
		serverID,
		MappingSyncStateSynced,
		MappingSyncStateUnknown,
		MappingDeleteResultDeleted,
		MappingDeleteResultAbsent,
	)
	if err != nil {
		return fmt.Errorf("check namespace mapping residuals: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var residuals []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return fmt.Errorf("scan namespace mapping residual: %w", err)
		}
		if PathsOverlap(p, workloadDir) {
			residuals = append(residuals, p)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate namespace mapping residuals: %w", err)
	}
	if len(residuals) > 0 {
		return apperr.New(
			http.StatusConflict,
			apperr.CodeConflict,
			"workload namespace has uncleaned mapping target residuals; delete remote contents before recreating this slug",
			map[string]any{
				"reason": "namespace_residuals_exist",
				"paths":  residuals,
			},
		)
	}
	return nil
}

func checkCrossWorkloadMappingConflictsTx(
	ctx context.Context,
	tx *sql.Tx,
	serverID string,
	excludeWorkloadID string,
	entries []ParsedMappingEntry,
) error {
	if len(entries) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT t.target_path
		FROM workload_mapping_targets t
		JOIN workload_mapping_refs r ON r.target_id = t.id
		WHERE t.server_id = ? AND r.active = 1 AND r.workload_id <> ?
		ORDER BY t.target_path ASC`,
		serverID,
		excludeWorkloadID,
	)
	if err != nil {
		return fmt.Errorf("query active server mapping targets: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	var otherPaths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return fmt.Errorf("scan active server mapping target: %w", err)
		}
		otherPaths = append(otherPaths, p)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate active server mapping targets: %w", err)
	}

	for _, entry := range entries {
		for _, other := range otherPaths {
			if PathsOverlap(entry.RemoteAbsPath, other) {
				conflictPaths := []string{entry.RemoteAbsPath}
				if other != entry.RemoteAbsPath {
					conflictPaths = append(conflictPaths, other)
				}
				return apperr.New(
					http.StatusBadRequest,
					apperr.CodeValidationError,
					fmt.Sprintf("data_mappings target %q overlaps with active mapping target %q on this server", entry.RemoteAbsPath, other),
					map[string]any{
						"field":  "data_mappings",
						"reason": "cross_workload_path_conflict",
						"paths":  conflictPaths,
					},
				)
			}
		}
	}
	return nil
}

func syncWorkloadMappingRefsTx(
	ctx context.Context,
	tx *sql.Tx,
	serverID string,
	workloadID string,
	workloadSlug string,
	workloadName string,
	entries []ParsedMappingEntry,
	now string,
) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE workload_mapping_refs
		SET active = 0, updated_at = ?
		WHERE workload_id = ?`,
		now, workloadID,
	); err != nil {
		return fmt.Errorf("deactivate previous workload mapping refs: %w", err)
	}

	for _, entry := range entries {
		var (
			targetID         string
			existingKind     string
			existingState    string
			lastDeleteResult string
		)
		err := tx.QueryRowContext(ctx, `
			SELECT id, kind, sync_state, last_delete_result
			FROM workload_mapping_targets
			WHERE server_id = ? AND target_path = ?`,
			serverID, entry.RemoteAbsPath,
		).Scan(&targetID, &existingKind, &existingState, &lastDeleteResult)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			targetID = uuid.NewString()
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO workload_mapping_targets (
					id, server_id, target_path, kind, workload_slug,
					sync_state, first_seen_at, last_synced_at, last_delete_result, last_delete_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, '', NULL)`,
				targetID, serverID, entry.RemoteAbsPath, entry.Kind, workloadSlug,
				MappingSyncStateConfiguredOnly, now,
			); err != nil {
				return fmt.Errorf("insert workload mapping target %q: %w", entry.RemoteAbsPath, err)
			}

		case err != nil:
			return fmt.Errorf("query workload mapping target %q: %w", entry.RemoteAbsPath, err)

		default:
			// Keep sync_state for existing remote targets unless remote deletion was already confirmed,
			// or target kind changed (a new kind must never inherit synced remote-delete authority).
			switch {
			case lastDeleteResult == MappingDeleteResultDeleted || lastDeleteResult == MappingDeleteResultAbsent:
				if _, err := tx.ExecContext(ctx, `
					UPDATE workload_mapping_targets
					SET kind = ?, workload_slug = ?, sync_state = ?, last_synced_at = NULL, last_delete_result = '', last_delete_at = NULL
					WHERE id = ?`,
					entry.Kind, workloadSlug, MappingSyncStateConfiguredOnly, targetID,
				); err != nil {
					return fmt.Errorf("reset deleted workload mapping target %q: %w", entry.RemoteAbsPath, err)
				}
			case existingKind != entry.Kind:
				nextState := existingState
				if nextState == MappingSyncStateSynced {
					nextState = MappingSyncStateUnknown
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE workload_mapping_targets
					SET kind = ?, workload_slug = ?, sync_state = ?, last_synced_at = NULL
					WHERE id = ?`,
					entry.Kind, workloadSlug, nextState, targetID,
				); err != nil {
					return fmt.Errorf("switch kind for workload mapping target %q: %w", entry.RemoteAbsPath, err)
				}
			default:
				if _, err := tx.ExecContext(ctx, `
					UPDATE workload_mapping_targets
					SET kind = ?, workload_slug = ?
					WHERE id = ?`,
					entry.Kind, workloadSlug, targetID,
				); err != nil {
					return fmt.Errorf("update workload mapping target %q: %w", entry.RemoteAbsPath, err)
				}
			}
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workload_mapping_refs (
				target_id, workload_id, workload_slug, workload_name,
				raw_mapping, active, detached, updated_at
			) VALUES (?, ?, ?, ?, ?, 1, 0, ?)
			ON CONFLICT(target_id, workload_id) DO UPDATE SET
				workload_slug = excluded.workload_slug,
				workload_name = excluded.workload_name,
				raw_mapping   = excluded.raw_mapping,
				active        = 1,
				detached      = 0,
				updated_at    = excluded.updated_at`,
			targetID, workloadID, workloadSlug, workloadName, entry.RawMapping, now,
		); err != nil {
			return fmt.Errorf("upsert workload mapping ref %q: %w", entry.RemoteAbsPath, err)
		}
	}

	return nil
}

func deactivateWorkloadMappingRefsTx(ctx context.Context, tx *sql.Tx, workloadID string, detached bool) error {
	now := clock.FormatRFC3339(clock.Now())
	if detached {
		if _, err := tx.ExecContext(ctx, `
			UPDATE workload_mapping_refs
			SET active = 0, detached = 1, updated_at = ?
			WHERE workload_id = ?`,
			now, workloadID,
		); err != nil {
			return fmt.Errorf("detach workload mapping refs: %w", err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE workload_mapping_refs
		SET active = 0, updated_at = ?
		WHERE workload_id = ?`,
		now, workloadID,
	); err != nil {
		return fmt.Errorf("deactivate workload mapping refs: %w", err)
	}
	return nil
}
