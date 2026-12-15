package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/artifact"
)

const DefinitionFile = "stackpier-backup.json"

type Output struct {
	Path       string `json:"path"`
	Type       string `json:"type"`
	Required   bool   `json:"required"`
	AllowEmpty bool   `json:"allow_empty"`
}

type Method struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Description     string   `json:"description,omitempty"`
	Kind            string   `json:"kind"`
	Entry           string   `json:"entry,omitempty"`
	Interpreter     string   `json:"interpreter,omitempty"`
	Dependencies    []string `json:"dependencies"`
	Sources         []string `json:"sources,omitempty"`
	RequiresRunning bool     `json:"requires_running"`
	ContainerAccess bool     `json:"container_access"`
	RunAs           string   `json:"run_as"`
	EnvNames        []string `json:"env_names"`
	TimeoutSec      int      `json:"timeout_sec"`
	MaxBytes        int64    `json:"max_bytes"`
	MaxEntries      int      `json:"max_entries"`
	FormatID        string   `json:"format_id"`
	FormatVersion   int      `json:"format_version"`
	Outputs         []Output `json:"outputs"`
}

type RestoreProfile struct {
	ID            string   `json:"id"`
	FormatID      string   `json:"format_id"`
	FormatVersion int      `json:"format_version"`
	WorkloadTypes []string `json:"workload_types"`
	Compatibility string   `json:"compatibility"`
	Mode          string   `json:"mode"`
	Target        string   `json:"target"`
	Owner         string   `json:"owner"`
	Permissions   uint32   `json:"permissions"`
	Checks        []string `json:"checks,omitempty"`
}

func (p RestoreProfile) RequiredChecks() []string {
	if p.FormatID == "mysql-full-sql" && len(p.Checks) == 0 {
		return []string{"tables", "records", "routines", "accounts", "login"}
	}
	return append([]string{}, p.Checks...)
}

type VerifiedMethod struct {
	Method
	Files  []artifact.Entry `json:"files"`
	Digest string           `json:"digest"`
}

type Definition struct {
	TemplateID      string           `json:"template_id"`
	Version         int64            `json:"version"`
	Digest          string           `json:"digest"`
	Enabled         bool             `json:"enabled"`
	Revision        int              `json:"revision"`
	Valid           bool             `json:"valid"`
	Reason          string           `json:"reason,omitempty"`
	Methods         []VerifiedMethod `json:"methods"`
	RestoreProfiles []RestoreProfile `json:"restore_profiles"`
}

var (
	methodIDPattern = regexp.MustCompile("^[a-z0-9_-]{1,64}$")
	ownerPattern    = regexp.MustCompile("^[a-z_][a-z0-9_-]{0,31}$")
	envPattern      = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")
)

func definitionInvalid(reason string) error {
	return apperr.New(422, "BACKUP_INCOMPATIBLE", "模板备份定义不完整或不兼容", map[string]string{"reason": reason})
}

// encoding/json alone accepts repeated keys and case-insensitive aliases.
func exactKeys(d *json.Decoder, depth int) bool {
	if depth > 12 {
		return false
	}
	v, err := d.Token()
	if err != nil || v == nil {
		return false
	}
	delim, ok := v.(json.Delim)
	if !ok {
		return true
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			tok, e := d.Token()
			k, ok := tok.(string)
			if e != nil || !ok || seen[k] || strings.ToLower(k) != k {
				return false
			}
			seen[k] = true
		}
		if !exactKeys(d, depth+1) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}

func validDefinitionPath(p string) bool {
	return p != "." && fs.ValidPath(p) && !strings.ContainsAny(p, "\\*?[]:") && strings.IndexFunc(p, unicode.IsControl) < 0 && strings.TrimSpace(p) == p
}

func addRoot(roots map[string]bool, p string) bool {
	if !validDefinitionPath(p) {
		return false
	}
	for root := range roots {
		if p == root || strings.HasPrefix(p, root+"/") || strings.HasPrefix(root, p+"/") {
			return false
		}
	}
	roots[p] = true
	return true
}

func checkMethod(m Method, entries map[string]artifact.Entry) (VerifiedMethod, error) {
	out := VerifiedMethod{Method: m, Files: []artifact.Entry{}}
	invalid := definitionInvalid("invalid_method")
	if !methodIDPattern.MatchString(m.ID) || strings.TrimSpace(m.Name) == "" || !methodIDPattern.MatchString(m.FormatID) || m.FormatVersion < 1 ||
		m.MaxBytes < 1 || m.MaxEntries < 1 || m.TimeoutSec < 1 || m.TimeoutSec > 2147483647 || !ownerPattern.MatchString(m.RunAs) || len(m.Outputs) == 0 {
		return out, invalid
	}
	seen := map[string]bool{}
	for _, key := range m.EnvNames {
		if seen[key] || !envPattern.MatchString(key) || strings.HasPrefix(key, "STACKPIER_") || strings.HasPrefix(key, "LD_") ||
			strings.HasPrefix(key, "DOCKER_") || strings.HasPrefix(key, "COMPOSE_") ||
			strings.HasPrefix(key, "PYTHON") || slices.Contains([]string{"PATH", "HOME", "USER", "LOGNAME", "ENV", "BASH_ENV", "SHELL", "IFS", "CDPATH", "GCONV_PATH", "SHELLOPTS", "PS4"}, key) {
			return out, invalid
		}
		seen[key] = true
	}
	roots := map[string]bool{}
	for _, v := range m.Outputs {
		if !addRoot(roots, v.Path) || (v.Type != "file" && v.Type != "directory") {
			return out, invalid
		}
	}
	if m.FormatID == "mysql-full-sql" && (m.Kind != "script" || m.FormatVersion != 1 || len(m.Outputs) != 1 || m.Outputs[0] != (Output{Path: "all_databases.sql", Type: "file", Required: true})) {
		return out, invalid
	}
	switch m.Kind {
	case "paths":
		if len(m.Sources) == 0 || m.Entry != "" || m.Interpreter != "" || len(m.Dependencies) > 0 || len(m.EnvNames) > 0 || m.ContainerAccess || len(m.Sources) != len(roots) {
			return out, invalid
		}
		for _, p := range m.Sources {
			if !roots[p] {
				return out, invalid
			}
			delete(roots, p)
		}
	case "script", "program":
		if len(m.Sources) != 0 || m.Dependencies == nil {
			return out, invalid
		}
		if m.Kind == "script" {
			if !slices.Contains([]string{"/bin/sh", "/bin/bash", "/usr/bin/bash", "/usr/bin/sh", "/usr/bin/python3"}, m.Interpreter) {
				return out, invalid
			}
		} else if m.Interpreter != "" {
			return out, invalid
		}
		seen := map[string]bool{}
		for _, p := range append([]string{m.Entry}, m.Dependencies...) {
			file, ok := entries[p]
			if seen[p] || !ok || !validDefinitionPath(p) || file.Type != "file" || file.SHA == "" || file.Mode&0022 != 0 || p == DefinitionFile {
				return out, invalid
			}
			seen[p] = true
			out.Files = append(out.Files, file)
		}
	default:
		return out, invalid
	}
	// Presentation changes do not extend execution authority.
	approval := out
	approval.Name, approval.Description = "", ""
	b, _ := json.Marshal(approval)
	out.Digest = definitionSHA(b)
	return out, nil
}

func definitionSHA(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func parseDefinition(raw []byte, snapshot artifact.Version) (Definition, error) {
	var declaration struct {
		Version  int              `json:"schema_version"`
		Methods  []Method         `json:"methods"`
		Profiles []RestoreProfile `json:"restore_profiles"`
	}
	d := Definition{TemplateID: snapshot.TemplateID, Version: snapshot.Number, Digest: definitionSHA(raw), Methods: []VerifiedMethod{}, RestoreProfiles: []RestoreProfile{}}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if len(raw) > 1<<20 || !utf8.Valid(raw) || !json.Valid(raw) || !exactKeys(json.NewDecoder(bytes.NewReader(raw)), 0) || dec.Decode(&declaration) != nil || declaration.Version != 1 || len(declaration.Methods) == 0 && len(declaration.Profiles) == 0 {
		return d, definitionInvalid("invalid_definition")
	}
	entries := map[string]artifact.Entry{}
	for _, e := range snapshot.Entries {
		entries[e.Path] = e
	}
	ids := map[string]bool{}
	for _, m := range declaration.Methods {
		if ids[m.ID] {
			return d, definitionInvalid("duplicate_method")
		}
		ids[m.ID] = true
		method, err := checkMethod(m, entries)
		if err != nil {
			return d, err
		}
		d.Methods = append(d.Methods, method)
	}
	ids = map[string]bool{}
	for _, p := range declaration.Profiles {
		if ids[p.ID] || !methodIDPattern.MatchString(p.ID) || !methodIDPattern.MatchString(p.FormatID) || p.FormatVersion <= 0 || len(p.WorkloadTypes) == 0 || strings.TrimSpace(p.Compatibility) == "" ||
			p.Mode != "copy_before_start" && p.Mode != "application_managed" || !ownerPattern.MatchString(p.Owner) || p.Permissions > 0777 || p.Permissions&0700 != 0700 || p.Permissions&0002 != 0 {
			return d, definitionInvalid("invalid_restore_profile")
		}
		ids[p.ID] = true
		seen := map[string]bool{}
		for _, kind := range p.WorkloadTypes {
			if seen[kind] || !slices.Contains([]string{"binary", "systemd_service", "systemd_timer", "docker_compose"}, kind) {
				return d, definitionInvalid("invalid_restore_profile")
			}
			seen[kind] = true
		}
		if len(p.Checks) > 100 {
			return d, definitionInvalid("invalid_restore_profile")
		}
		checks := map[string]bool{}
		for _, key := range p.Checks {
			if key == "" || len(key) > 256 || strings.TrimSpace(key) != key || checks[key] || strings.IndexFunc(key, unicode.IsControl) >= 0 {
				return d, definitionInvalid("invalid_restore_profile")
			}
			checks[key] = true
		}
		if !validDefinitionPath(p.Target) || strings.Contains(p.Target, "/") || entries[p.Target].Path != "" ||
			p.FormatID == "mysql-full-sql" && (p.Target != "sql" || p.Mode != "copy_before_start" || entries["data"].Path != "" || p.FormatVersion != 1) {
			return d, definitionInvalid("unsafe_target")
		}
		d.RestoreProfiles = append(d.RestoreProfiles, p)
	}
	d.Valid = true
	return d, nil
}

// ReadDefinition reads immutable registered bytes. A matching filename alone
// never authorizes execution. Enabling applies to the template UUID only.
func ReadDefinition(ctx context.Context, db *sql.DB, templates *artifact.Projects, templateID string, version int64) (Definition, error) {
	chain, err := templates.Chain(ctx, templateID, version, version)
	if err != nil {
		return Definition{}, err
	}
	v := chain[len(chain)-1]
	d := Definition{TemplateID: templateID, Version: v.Number, Reason: "definition_missing", Methods: []VerifiedMethod{}, RestoreProfiles: []RestoreProfile{}}
	for _, e := range v.Entries {
		if e.Path != DefinitionFile || e.Type != "file" {
			continue
		}
		f, err := templates.OpenSnapshot(templateID, v.Number, DefinitionFile)
		if err != nil {
			return d, err
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
		if err != nil {
			return d, err
		}
		if len(b) > 1<<20 || definitionSHA(b) != e.SHA {
			return d, definitionInvalid("invalid_definition")
		}
		d, err = parseDefinition(b, v)
		if err == nil {
			for _, m := range d.Methods {
				if m.Kind != "program" || m.Files[0].Mode&0111 != 0 {
					continue
				}
				file, openErr := templates.OpenSnapshot(templateID, v.Number, m.Entry)
				if openErr != nil {
					err = openErr
					break
				}
				src, ok := file.(io.ReaderAt)
				valid := ok && nativeProgram(src)
				file.Close()
				if !valid {
					err = definitionInvalid("invalid_program")
					break
				}
			}
		}
		if err != nil {
			return Definition{TemplateID: templateID, Version: v.Number, Digest: e.SHA, Reason: "invalid_definition", Methods: []VerifiedMethod{}, RestoreProfiles: []RestoreProfile{}}, err
		}
		d.TemplateID = templateID
		err = db.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM backup_template_settings WHERE template_id=?),0)", templateID).Scan(&d.Revision)
		d.Enabled = err == nil && d.Revision > 0
		if !d.Enabled {
			d.Reason = "definition_disabled"
		}
		return d, err
	}
	return d, nil
}

// ValidateExport enforces the approved output contract independently of SSH.
func ValidateExport(data []byte, m VerifiedMethod) ([]Entry, int64, error) {
	var entries []Entry
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if !json.Valid(data) || !utf8.Valid(data) || !exactKeys(json.NewDecoder(bytes.NewReader(data)), 0) || dec.Decode(&entries) != nil {
		return nil, 0, definitionInvalid("source_unverified")
	}
	n, err := validateEntries(entries, m.MaxBytes, m.MaxEntries, false)
	if err != nil {
		return nil, 0, err
	}
	seen := map[string]Entry{}
	populated := map[string]bool{}
	for i, e := range entries {
		if i > 0 && entries[i-1].Path >= e.Path {
			return nil, 0, definitionInvalid("source_unverified")
		}
		approved := false
		for _, out := range m.Outputs {
			if e.Path == out.Path && e.Type == out.Type || e.Type == "directory" && strings.HasPrefix(out.Path, e.Path+"/") {
				approved = true
			}
			if out.Type == "directory" && strings.HasPrefix(e.Path, out.Path+"/") {
				approved = true
				populated[out.Path] = true
			}
		}
		if !approved {
			return nil, 0, definitionInvalid("source_unverified")
		}
		seen[e.Path] = e
	}
	for _, out := range m.Outputs {
		entry, exists := seen[out.Path]
		if !exists && out.Required || exists && !out.AllowEmpty && entry.Size == 0 && !populated[out.Path] {
			return nil, 0, definitionInvalid("format_mismatch")
		}
	}
	return entries, n, nil
}
