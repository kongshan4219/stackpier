package artifact

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
)

type VersionInfo struct {
	Number   int64  `json:"version"`
	State    string `json:"state"`
	Digest   string `json:"-"`
	manifest Version
}
type history struct {
	templateID string
	Binding    *templateBinding `json:",omitempty"`
	Versions   []VersionInfo
	Digests    []string
	ID         string
	Bytes      int64
}

func (h history) latest() *VersionInfo {
	if len(h.Versions) == 0 {
		return nil
	}
	return &h.Versions[len(h.Versions)-1]
}

type projectState struct {
	Work    tree
	History history
}

func (s projectState) changed() bool {
	v := s.History.latest()
	return v == nil && len(s.Work.Entries) > 0 || v != nil && !equalContent(s.Work.Entries, v.manifest.Entries)
}
func (p *Projects) inspect(ctx context.Context, name string) (projectState, error) {
	return p.inspectAt(ctx, name, p.dir(name))
}
func (p *Projects) inspectAt(ctx context.Context, name, dir string) (projectState, error) {
	var s projectState
	work, err := p.readTree(ctx, dir, working, "")
	if err != nil {
		return s, err
	}
	s.Work = work
	s.History, err = p.historyAt(ctx, name, dir)
	return s, err
}
func (p *Projects) history(ctx context.Context, name string) (history, error) {
	return p.historyAt(ctx, name, p.dir(name))
}
func (p *Projects) historyAt(ctx context.Context, name, dir string) (history, error) {
	return p.historyFrom(ctx, name, dir, 0)
}

// Earlier, indexed versions participate in predecessor validation only when
// building a deployment chain. Their bodies may be undergoing reclamation.
func (p *Projects) historyFrom(ctx context.Context, name, dir string, from int64) (history, error) {
	h := history{Versions: []VersionInfo{}}
	if _, _, err := checkNode(dir, true, p.mount); err != nil {
		return h, err
	}
	base := filepath.Join(dir, historyDir)
	_, id, err := checkNode(base, true, p.mount)
	var numbers []int64
	if err == nil {
		h.ID = id
		dirs, e := os.ReadDir(base)
		if e != nil {
			return h, e
		}
		for _, d := range dirs {
			if d.Name() == bindingFile {
				h.Binding, err = p.readBinding(base)
				if err != nil || h.Binding == nil || (h.Binding.Name != name && h.Binding.ID != name) {
					return h, conflict("history_conflict")
				}
				h.templateID = h.Binding.ID
				info, e := d.Info()
				if e != nil {
					return h, e
				}
				h.Bytes += info.Size()
				continue
			}
			n, e := strconv.ParseInt(d.Name(), 10, 64)
			if e != nil || n <= 0 || n > 253402300799999 || strconv.FormatInt(n, 10) != d.Name() || !d.IsDir() {
				return h, conflict("invalid_version")
			}
			numbers = append(numbers, n)
		}
		slices.Sort(numbers)
	} else if !os.IsNotExist(err) {
		return h, err
	}

	key, err := p.templateKey(ctx, name)
	if err != nil {
		return h, err
	}
	rows, err := p.db.QueryContext(ctx, "SELECT version,manifest_sha256,state FROM template_versions WHERE template_id=? ORDER BY version", key)
	if err != nil {
		return h, err
	}
	expected := map[int64]string{}
	states := map[int64]string{}
	var missing int64
	for rows.Next() {
		var n int64
		var digest, state string
		if err = rows.Scan(&n, &digest, &state); err != nil {
			rows.Close()
			return h, err
		}
		expected[n] = digest
		states[n] = state
		if missing == 0 {
			if _, found := slices.BinarySearch(numbers, n); !found {
				missing = n
			}
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return h, err
	}
	damaged := func(n int64, reason string) (history, error) {
		h.Versions = append(h.Versions, VersionInfo{Number: n, State: "damaged"})
		path := historyDir + "/" + strconv.FormatInt(n, 10)
		return h, apperr.New(409, apperr.CodeConflict, "历史版本无法核验，请检查对应的版本目录", map[string]string{"reason": reason, "path": path})
	}
	var latest sql.NullInt64
	var indexedID string
	if err = p.db.QueryRowContext(ctx, "SELECT max(latest_version),coalesce(max(template_id),'') FROM project_templates WHERE template_id=?", key).Scan(&latest, &indexedID); err != nil {
		return h, err
	}
	if indexedID != "" {
		if filepath.Base(dir) == indexedID && (h.Binding == nil || h.Binding.Layout != 1) {
			return h, conflict("history_conflict")
		}
		if h.templateID != "" && indexedID != h.templateID {
			return h, conflict("history_conflict")
		}
		h.templateID = indexedID
	}
	if latest.Valid && missing == 0 && !slices.Contains(numbers, latest.Int64) {
		return damaged(latest.Int64, "history_missing")
	}
	var prev int64
	for _, n := range numbers {
		// Diagnose the missing indexed predecessor before validating the
		// next intact manifest. Preserve the verified prefix for the UI.
		if missing != 0 && n > missing {
			return damaged(missing, "history_missing")
		}
		path := filepath.Join(base, strconv.FormatInt(n, 10))
		skipBody := n < from && expected[n] != ""
		var contents tree
		if skipBody {
			if _, _, e := checkNode(path, true, p.mount); e != nil {
				return damaged(n, "history_conflict")
			}
			if _, _, e := checkNode(filepath.Join(path, manifestFile), false, p.mount); e != nil {
				return damaged(n, "manifest_missing")
			}
		} else {
			var e error
			contents, e = p.readTree(ctx, path, snapshot, "")
			if e != nil {
				return h, e
			}
			h.Bytes += contents.Bytes
		}
		raw, e := os.ReadFile(filepath.Join(path, manifestFile))
		if e != nil {
			return damaged(n, "manifest_missing")
		}
		info := VersionInfo{Number: n, Digest: checksum(raw), State: "complete"}
		h.Digests = append(h.Digests, info.Digest)
		v := &info.manifest
		if json.Unmarshal(raw, v) != nil || !h.owns(name, *v) || v.Number != n || !hasFiles(v.Entries) ||
			(prev == 0 && v.Previous != nil) || (prev != 0 && (v.Previous == nil || *v.Previous != prev)) {
			return damaged(n, "history_conflict")
		}
		if digest, ok := expected[n]; ok && digest != info.Digest {
			return damaged(n, "history_conflict")
		}
		if skipBody {
			info.State = states[n]
		} else if contents.Pruned && len(contents.Entries) == 0 {
			info.State = "pruned"
		} else if states[n] == "incomplete" && !contents.Pruned && remainingEntries(v.Entries, contents.Entries) {
			info.State = "incomplete"
		} else if contents.Pruned || states[n] == "pruned" || !slices.Equal(v.Entries, contents.Entries) {
			return damaged(n, "snapshot_damaged")
		}
		h.Versions = append(h.Versions, info)
		prev = n
	}
	if missing != 0 {
		return damaged(missing, "history_missing")
	}
	if h.Binding != nil && h.Binding.Through > 0 && !slices.Contains(numbers, h.Binding.Through) {
		return damaged(h.Binding.Through, "history_missing")
	}
	if indexedID == "" && h.templateID != "" {
		var taken bool
		if err = p.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM project_templates WHERE template_id=?)", h.templateID).Scan(&taken); err != nil {
			return h, err
		}
		if taken {
			return h, conflict("history_conflict")
		}
	}
	return h, nil
}

func (h *history) owns(name string, v Version) bool {
	if v.TemplateID == "" {
		if last := h.latest(); last != nil && last.manifest.TemplateID != "" {
			return false
		}
		if h.Binding != nil {
			return v.Name == h.Binding.LegacyName && v.Number <= h.Binding.Through
		}
		return v.Name == name
	}
	if uuid.Validate(v.TemplateID) != nil || h.templateID != "" && h.templateID != v.TemplateID {
		return false
	}
	h.templateID = v.TemplateID
	return v.Name == name || h.Binding != nil && (h.Binding.Name == v.Name || v.Number <= h.Binding.Through && validateName(v.Name) == nil)
}

func (p *Projects) recoverIndex(ctx context.Context, name string) error {
	item, _, err := p.project(ctx, name)
	if err != nil {
		return err
	}
	if item.Missing {
		_, err = p.db.ExecContext(ctx, "UPDATE project_templates SET directory_missing=1 WHERE template_name=?", name)
		return err
	}
	h, err := p.history(ctx, name)
	if err != nil {
		return err
	}
	return p.index(ctx, name, h, nil)
}

// Only a freshly created template with no preexisting history starts verified.
// Rebuilding an index never clears a prior restriction on deployment relations.
func (p *Projects) index(ctx context.Context, name string, h history, finish func(*sql.Tx) error) error {
	id, label, err := p.ensureDirectory(ctx, name, h)
	if err != nil {
		return err
	}
	if p.staging {
		return nil
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var latest *int64
	if v := h.latest(); v != nil {
		latest = &v.Number
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO project_templates(template_id,template_name,latest_version,deployment_relations_verified)
 VALUES(?,?,?,?) ON CONFLICT(template_id) DO UPDATE SET latest_version=excluded.latest_version,directory_missing=0,legacy_directory=0,problem=''`, id, label, latest, latest == nil); err != nil {
		return err
	}
	for _, v := range h.Versions {
		_, err = tx.ExecContext(ctx, `INSERT INTO template_versions(template_id,version,previous_version,manifest_sha256,state) VALUES(?,?,?,?,?)
 ON CONFLICT(template_id,version) DO UPDATE SET state=excluded.state`, id, v.Number, v.manifest.Previous, v.Digest, v.State)
		if err != nil {
			return err
		}
	}
	if finish != nil {
		if _, err = tx.ExecContext(ctx, "UPDATE project_templates SET has_updates=0 WHERE template_id=?", id); err != nil {
			return err
		}
		if err = finish(tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (p *Projects) Versions(ctx context.Context, name string, version int64) (any, error) {
	item, _, err := p.project(ctx, name)
	if err != nil {
		return nil, err
	}
	if item.Missing {
		return nil, missingProject()
	}
	h, err := p.history(ctx, name)
	if version == 0 {
		if err != nil && len(h.Versions) == 0 {
			return nil, err
		}
		slices.Reverse(h.Versions)
		return h.Versions, nil
	}
	for _, v := range h.Versions {
		if v.Number == version && v.State != "damaged" {
			return v.manifest, nil
		}
	}
	if err != nil {
		return nil, err
	}
	return nil, missingProject()
}

func (p *Projects) register(ctx context.Context, name, operation string, finish func(*sql.Tx, string) error) error {
	item, _, err := p.project(ctx, name)
	if err != nil {
		return err
	}
	if item.Missing {
		return missingProject()
	}
	if item.Locked {
		return conflict("locked")
	}
	before, err := p.inspect(ctx, name)
	if err != nil {
		return err
	}
	if before.Work.Locked {
		return conflict("locked")
	}
	if !hasFiles(before.Work.Entries) {
		return invalid("empty_project", "")
	}
	h := before.History
	if err = p.index(ctx, name, h, nil); err != nil {
		return err
	}
	// Directory import may have introduced the binding and history directory.
	if h.Binding == nil || h.Binding.Layout == 0 {
		before, err = p.inspect(ctx, name)
		if err != nil {
			return err
		}
		h = before.History
	}
	if !before.changed() {
		return p.index(ctx, name, h, func(tx *sql.Tx) error { return finish(tx, "unchanged") })
	}
	dir := p.dir(name)
	stage, err := p.prepareSnapshot(name, operation, before.Work.Entries)
	if err != nil {
		return err
	}
	tmp := stage.path(p)
	defer p.discardSnapshot(stage)
	copied, err := p.readTree(ctx, dir, working, tmp)
	if err != nil {
		return err
	}
	if fingerprint(copied) != fingerprint(before.Work) {
		return conflict("content_changed")
	}
	if item, _, err = p.project(ctx, name); err != nil {
		return err
	}
	version := Version{TemplateID: item.ID, Name: item.Name, Number: time.Now().UnixMilli(), Entries: copied.Entries}
	if last := h.latest(); last != nil {
		version.Previous = &last.Number
		version.Number = max(version.Number, last.Number+1)
		if version.Number <= last.Number {
			return conflict("invalid_version")
		}
	}
	if err = atomicJSON(filepath.Join(tmp, manifestFile), version); err != nil {
		return err
	}
	checked, err := p.readTree(ctx, tmp, snapshot, "")
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(tmp, manifestFile))
	var published Version
	if err != nil || json.Unmarshal(raw, &published) != nil || fingerprint(published) != fingerprint(version) ||
		!slices.Equal(checked.Entries, copied.Entries) || checked.Pruned || checked.ID != stage.Identity {
		return conflict("snapshot_damaged")
	}
	current, err := p.inspect(ctx, name)
	if err != nil {
		return err
	}
	if fingerprint(before) != fingerprint(current) {
		return conflict("content_changed")
	}
	base := filepath.Join(dir, historyDir)
	if h.ID == "" {
		if err = os.Mkdir(base, 0700); err != nil {
			return err
		}
		if err = syncDirectory(dir); err != nil {
			return err
		}
	}
	target := filepath.Join(base, strconv.FormatInt(version.Number, 10))
	if err = durableMove(tmp, target); err != nil {
		return err
	}
	h, err = p.history(ctx, name)
	if err != nil {
		return err
	}
	if h.latest() == nil || h.latest().Number != version.Number || h.latest().Digest != checksum(raw) {
		return conflict("history_conflict")
	}
	return p.index(ctx, name, h, func(tx *sql.Tx) error { return finish(tx, "registered") })
}
