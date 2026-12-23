package artifact

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
)

// RegisteredVersionManifest represents a lightweight, metadata-only view of an
// indexed template version loaded strictly from the SQLite index and the
// version's manifest file (version.json), without scanning snapshot body files.
type RegisteredVersionManifest struct {
	Version  int64
	State    string
	Manifest *Version
	Reason   string
}

type indexedVersionRow struct {
	version        int64
	previous       sql.NullInt64
	manifestSHA256 string
	state          string
}

// RegisteredManifests reads all indexed versions of a template in descending
// version order by inspecting only index rows and each complete version's
// version.json manifest (never walking snapshot directories or hashing body
// files). It is intended for status/configuration display; execution paths
// must continue using Chain for full snapshot body verification.
func (p *Projects) RegisteredManifests(ctx context.Context, name string) ([]RegisteredVersionManifest, error) {
	item, _, err := p.project(ctx, name)
	if err != nil {
		return nil, err
	}
	key, err := p.templateKey(ctx, name)
	if err != nil {
		return nil, err
	}
	rows, err := p.db.QueryContext(ctx,
		"SELECT version, previous_version, manifest_sha256, state FROM template_versions WHERE template_id=? ORDER BY version ASC",
		key,
	)
	if err != nil {
		return nil, err
	}
	var indexed []indexedVersionRow
	for rows.Next() {
		var r indexedVersionRow
		if err = rows.Scan(&r.version, &r.previous, &r.manifestSHA256, &r.state); err != nil {
			rows.Close()
			return nil, err
		}
		indexed = append(indexed, r)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(indexed) == 0 {
		return []RegisteredVersionManifest{}, nil
	}

	markAll := func(reason string) []RegisteredVersionManifest {
		out := make([]RegisteredVersionManifest, len(indexed))
		for i, r := range indexed {
			out[len(indexed)-1-i] = RegisteredVersionManifest{
				Version: r.version,
				State:   r.state,
				Reason:  reason,
			}
		}
		return out
	}

	if item.Missing {
		return markAll("directory_missing"), nil
	}
	dir := p.dir(name)
	if _, _, err = checkNode(dir, true, p.mount); err != nil {
		if os.IsNotExist(err) {
			return markAll("directory_missing"), nil
		}
		return markAll("history_conflict"), nil
	}
	base := filepath.Join(dir, historyDir)
	if _, _, err = checkNode(base, true, p.mount); err != nil {
		if os.IsNotExist(err) {
			return markAll("snapshot_missing"), nil
		}
		return markAll("history_conflict"), nil
	}

	h := history{Versions: []VersionInfo{}}
	bindingPath := filepath.Join(base, bindingFile)
	if _, _, err = checkNode(bindingPath, false, p.mount); err == nil {
		h.Binding, err = p.readBinding(base)
		if err != nil || h.Binding == nil || (h.Binding.Name != name && h.Binding.ID != name) {
			return markAll("history_conflict"), nil
		}
		h.templateID = h.Binding.ID
	} else if !os.IsNotExist(err) {
		return markAll("history_conflict"), nil
	}

	if item.ID != "" {
		if filepath.Base(dir) == item.ID && (h.Binding == nil || h.Binding.Layout != 1) {
			return markAll("history_conflict"), nil
		}
		if h.templateID != "" && item.ID != h.templateID {
			return markAll("history_conflict"), nil
		}
		h.templateID = item.ID
	}

	out := make([]RegisteredVersionManifest, 0, len(indexed))
	var prev int64
	for _, r := range indexed {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		prevMatch := (prev == 0 && !r.previous.Valid) || (prev != 0 && r.previous.Valid && r.previous.Int64 == prev)
		if !prevMatch {
			out = append(out, RegisteredVersionManifest{Version: r.version, State: r.state, Reason: "history_conflict"})
			prev = r.version
			continue
		}
		if r.state != "complete" {
			out = append(out, RegisteredVersionManifest{Version: r.version, State: r.state, Reason: "snapshot_unavailable"})
			prev = r.version
			continue
		}

		verDir := filepath.Join(base, strconv.FormatInt(r.version, 10))
		if _, _, e := checkNode(verDir, true, p.mount); e != nil {
			reason := "history_conflict"
			if os.IsNotExist(e) {
				reason = "snapshot_missing"
			}
			out = append(out, RegisteredVersionManifest{Version: r.version, State: r.state, Reason: reason})
			prev = r.version
			continue
		}
		manifestPath := filepath.Join(verDir, manifestFile)
		if _, _, e := checkNode(manifestPath, false, p.mount); e != nil {
			reason := "history_conflict"
			if os.IsNotExist(e) {
				reason = "manifest_missing"
			}
			out = append(out, RegisteredVersionManifest{Version: r.version, State: r.state, Reason: reason})
			prev = r.version
			continue
		}
		raw, e := os.ReadFile(manifestPath)
		if e != nil {
			reason := "history_conflict"
			if os.IsNotExist(e) {
				reason = "manifest_missing"
			}
			out = append(out, RegisteredVersionManifest{Version: r.version, State: r.state, Reason: reason})
			prev = r.version
			continue
		}
		p.manifestReads.Add(1)

		var v Version
		if json.Unmarshal(raw, &v) != nil {
			out = append(out, RegisteredVersionManifest{Version: r.version, State: r.state, Reason: "manifest_damaged"})
			prev = r.version
			continue
		}
		digest := checksum(raw)
		if r.manifestSHA256 == "" || digest != r.manifestSHA256 {
			out = append(out, RegisteredVersionManifest{Version: r.version, State: r.state, Reason: "manifest_digest_mismatch"})
			prev = r.version
			continue
		}
		if !h.owns(name, v) || v.Number != r.version || !hasFiles(v.Entries) ||
			(prev == 0 && v.Previous != nil) || (prev != 0 && (v.Previous == nil || *v.Previous != prev)) {
			out = append(out, RegisteredVersionManifest{Version: r.version, State: r.state, Reason: "history_conflict"})
			prev = r.version
			continue
		}
		h.Versions = append(h.Versions, VersionInfo{Number: r.version, Digest: digest, State: r.state, manifest: v})
		vCopy := v
		out = append(out, RegisteredVersionManifest{Version: r.version, State: r.state, Manifest: &vCopy})
		prev = r.version
	}
	slices.Reverse(out)
	return out, nil
}
