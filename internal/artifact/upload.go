package artifact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
)

type uploadEntry struct {
	Path  string `json:"path"`
	Type  string `json:"type"`
	Index *int   `json:"file_index,omitempty"`
}
type uploadManifest struct {
	Name    string        `json:"template_name"`
	Token   string        `json:"upload_token"`
	Confirm bool          `json:"confirm_overwrite"`
	Auto    bool          `json:"auto_scan"`
	Entries []uploadEntry `json:"entries"`
}

func (p *Projects) Upload(ctx context.Context, reader *multipart.Reader) (Project, error) {
	var manifest uploadManifest
	part, err := reader.NextRawPart()
	if err != nil || part.FormName() != "manifest" || part.FileName() != "" {
		return Project{}, invalid("manifest_required", "manifest")
	}
	dec := json.NewDecoder(part)
	dec.DisallowUnknownFields()
	if dec.Decode(&manifest) != nil || dec.Decode(new(any)) != io.EOF {
		return Project{}, invalid("invalid_manifest", "manifest")
	}
	name := manifest.Name
	release, err := p.acquire(name)
	if err != nil {
		return Project{}, err
	}
	defer release()
	return p.receiveUpload(ctx, manifest, func(stage string, files map[string]string) error {
		return p.receive(ctx, reader, manifest, stage, files)
	})
}

func (p *Projects) receiveUpload(ctx context.Context, manifest uploadManifest, receive func(string, map[string]string) error) (Project, error) {
	name := manifest.Name
	preview, initial, err := p.uploadPreview(ctx, name)
	if err != nil {
		return Project{}, err
	}
	if err = p.verify("upload", name, manifest.Token, preview.Token); err != nil {
		return Project{}, err
	}
	if preview.Confirm && !manifest.Confirm {
		return Project{}, invalid("confirmation_required", "confirm_overwrite")
	}
	files, err := manifest.validate()
	if err != nil {
		return Project{}, err
	}
	id := uuid.NewString()
	dir := filepath.Join(p.private, "upload-"+id)
	if err = os.Mkdir(dir, 0700); err != nil {
		return Project{}, err
	}
	stage := filepath.Join(dir, "new")
	if err = os.Mkdir(stage, 0700); err != nil {
		return Project{}, err
	}
	op := uploadRecord{ID: id, Name: name, dir: dir, Old: initial.Work, History: fingerprint(initial.History), Plan: manifest.Entries}
	if _, op.New.ID, err = checkNode(stage, true, p.mount); err != nil {
		return Project{}, err
	}
	if err = op.save("receiving"); err != nil {
		return Project{}, err
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if e := p.recoverUpload(&op); e != nil {
			p.block(name)
		}
	}()
	if err = receive(stage, files); err != nil {
		return Project{}, err
	}
	if initial.Work.ID == "" && manifest.Auto {
		if err = createMarker(filepath.Join(stage, scanFile)); err != nil {
			return Project{}, err
		}
	}
	op.New, err = p.readTree(ctx, stage, working, "")
	if err != nil {
		return Project{}, err
	}
	if err = syncDirectory(stage); err != nil {
		return Project{}, err
	}
	if err = op.save("prepared"); err != nil {
		return Project{}, err
	}
	final, _, err := p.uploadPreview(ctx, name)
	if err != nil {
		return Project{}, err
	}
	if final.Token != preview.Token {
		return Project{}, stale()
	}
	if err = p.replace(ctx, &op); err != nil {
		return Project{}, err
	}
	if err = p.recoverUpload(&op); err != nil {
		return Project{}, err
	}
	committed = true
	if err = p.index(ctx, name, initial.History, nil); err != nil {
		return Project{}, err
	}
	item, _, err := p.project(ctx, name)
	return item, err
}

func (m uploadManifest) validate() (map[string]string, error) {
	return m.validateEntries(false)
}

func (m uploadManifest) validateEntries(allowEmpty bool) (map[string]string, error) {
	kinds := map[string]string{}
	files := map[string]string{}
	for _, e := range m.Entries {
		if err := validatePath(e.Path); err != nil {
			return nil, err
		}
		key := gateName(e.Path)
		if _, ok := kinds[key]; ok {
			return nil, invalid("duplicate_path", e.Path)
		}
		kinds[key] = e.Type
		switch e.Type {
		case "directory":
			if e.Index != nil {
				return nil, invalid("invalid_index", e.Path)
			}
		case "file":
			if e.Index == nil || *e.Index < 0 {
				return nil, invalid("invalid_index", e.Path)
			}
			field := "file_" + strconv.Itoa(*e.Index)
			if _, ok := files[field]; ok {
				return nil, invalid("duplicate_index", e.Path)
			}
			files[field] = e.Path
		default:
			return nil, invalid("invalid_type", e.Path)
		}
	}
	if !allowEmpty && len(files) == 0 {
		return nil, invalid("empty_project", "entries")
	}
	for i := 0; i < len(files); i++ {
		if files["file_"+strconv.Itoa(i)] == "" {
			return nil, invalid("invalid_index", "entries")
		}
	}
	for _, e := range m.Entries {
		if parent := path.Dir(e.Path); parent != "." && kinds[gateName(parent)] != "directory" {
			return nil, invalid("missing_directory", e.Path)
		}
	}
	return files, nil
}
func (p *Projects) receive(ctx context.Context, reader *multipart.Reader, m uploadManifest, stage string, files map[string]string) error {
	dirs := []string{}
	for _, e := range m.Entries {
		if e.Type != "directory" {
			continue
		}
		dst := filepath.Join(stage, filepath.FromSlash(e.Path))
		if err := os.MkdirAll(dst, 0755); err != nil {
			return err
		}
		if err := os.Chmod(dst, 0755); err != nil {
			return err
		}
		dirs = append(dirs, dst)
	}
	remaining := p.max
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return invalid("incomplete_upload", "")
		}
		field := part.FormName()
		rel, ok := files[field]
		if !ok {
			return invalid("unexpected_field", "")
		}
		_, params, e := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		name := params["filename"]
		if e != nil || !validComponent(name) {
			return invalid("invalid_filename", rel)
		}
		if reserved(name) {
			return invalid("reserved_name", rel)
		}
		delete(files, field)
		dst := filepath.Join(stage, filepath.FromSlash(rel))
		out, e := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return e
		}
		n, e := io.Copy(out, io.LimitReader(part, remaining))
		if e != nil {
			out.Close()
			return invalid("incomplete_upload", rel)
		}
		remaining -= n
		var extra [1]byte
		if n, err := part.Read(extra[:]); n > 0 {
			out.Close()
			return apperr.New(413, apperr.CodePayloadTooLarge, "目录内容超过上传限制", map[string]int64{"max_bytes": p.max})
		} else if err != io.EOF {
			out.Close()
			return invalid("incomplete_upload", rel)
		}
		if err = errors.Join(out.Chmod(0644), out.Sync(), out.Close()); err != nil {
			return err
		}
	}
	if len(files) != 0 {
		return invalid("missing_files", "entries")
	}
	slices.Sort(dirs)
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncDirectory(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}

type uploadMove struct {
	Path      string `json:"path"`
	ID        string `json:"identity"`
	Direction string `json:"direction"`
	State     string `json:"state"`
}
type uploadRecord struct {
	ID       string        `json:"operation_id"`
	Name     string        `json:"template_name"`
	Phase    string        `json:"phase"`
	Old      tree          `json:"old_entries"`
	New      tree          `json:"new_entries"`
	History  string        `json:"history"`
	BackupID string        `json:"backup_identity"`
	Plan     []uploadEntry `json:"receiving_entries,omitempty"`
	Identity string        `json:"identity"`
	Checksum string        `json:"checksum"`
	Moves    []uploadMove  `json:"moves"`
	dir      string
}

// Independent immutable ownership lets a torn progress record quarantine
// only its template, even if the new directory was not yet installed.
type uploadOwner struct{ ID, Name, Identity string }

func (op *uploadRecord) save(phase string) error {
	if op.Identity == "" {
		id, _, err := fileIdentity(op.dir)
		if err != nil {
			return err
		}
		op.Identity = id
		if err = atomicJSON(filepath.Join(op.dir, "owner.json"), uploadOwner{op.ID, op.Name, id}); err != nil {
			return err
		}
	}
	op.Phase = phase
	op.Checksum = ""
	op.Checksum = fingerprint(op)
	if err := atomicJSON(filepath.Join(op.dir, "record.json"), op); err != nil {
		// A failed directory sync may follow a successful atomic rename.
		// Leave the on-disk decision to startup recovery.
		op.Phase = "unconfirmed"
		return err
	}
	return syncDirectory(filepath.Dir(op.dir))
}
func (p *Projects) movePaths(op *uploadRecord, m uploadMove) (string, string, error) {
	root := p.dir(op.Name)
	if m.Direction == "create" && m.Path == "" {
		return filepath.Join(op.dir, "new"), root, nil
	}
	if !validComponent(m.Path) || reserved(m.Path) {
		return "", "", os.ErrInvalid
	}
	switch m.Direction {
	case "backup":
		return filepath.Join(root, m.Path), filepath.Join(op.dir, "old", m.Path), nil
	case "install":
		return filepath.Join(op.dir, "new", m.Path), filepath.Join(root, m.Path), nil
	}
	return "", "", os.ErrInvalid
}
func (p *Projects) replace(ctx context.Context, op *uploadRecord) error {
	backup := filepath.Join(op.dir, "old")
	if err := os.Mkdir(backup, 0700); err != nil {
		return err
	}
	if op.Old.ID == "" {
		op.Moves = []uploadMove{{ID: op.New.ID, Direction: "create"}}
	} else {
		for _, src := range []struct {
			data        tree
			dir, action string
		}{{op.Old, p.dir(op.Name), "backup"}, {op.New, filepath.Join(op.dir, "new"), "install"}} {
			for _, e := range src.data.Entries {
				if strings.Contains(e.Path, "/") {
					continue
				}
				_, id, err := checkNode(filepath.Join(src.dir, e.Path), e.Type == "directory", p.mount)
				if err != nil {
					return err
				}
				op.Moves = append(op.Moves, uploadMove{Path: e.Path, ID: id, Direction: src.action})
			}
		}
	}
	_, backupID, err := checkNode(backup, true, p.mount)
	if err != nil {
		return err
	}
	op.BackupID = backupID
	op.Plan = nil
	if err := op.save("replacing"); err != nil {
		return err
	}
	for i, m := range op.Moves {
		if err := ctx.Err(); err != nil {
			return err
		}
		src, dst, err := p.movePaths(op, m)
		if err != nil {
			return err
		}
		if op.Old.ID != "" {
			if err = p.checkOriginal(op); err != nil {
				return err
			}
		}
		op.Moves[i].State = "moving"
		if err = op.save("replacing"); err != nil {
			return err
		}
		if id, mount, e := fileIdentity(src); e != nil || mount != p.mount || id != m.ID {
			return stale()
		}
		if err = durableMove(src, dst); err != nil {
			return err
		}
		op.Moves[i].State = "moved"
		if err = op.save("replacing"); err != nil {
			return err
		}
	}
	if op.Old.ID != "" {
		if err := p.checkOriginal(op); err != nil {
			return err
		}
		h, err := p.history(ctx, op.Name)
		if err != nil || fingerprint(h) != op.History {
			return stale()
		}
		old, err := p.readTree(ctx, backup, business, "")
		if err != nil || !slices.Equal(old.Entries, op.Old.Entries) {
			return stale()
		}
	}
	installed, err := p.readTree(ctx, p.dir(op.Name), working, "")
	if err != nil || installed.Locked || !slices.Equal(installed.Entries, op.New.Entries) {
		return stale()
	}
	if op.Old.ID == "" && fingerprint(installed) != fingerprint(op.New) {
		return stale()
	}
	return op.save("committed")
}

func (p *Projects) checkOriginal(op *uploadRecord) error {
	dir := p.dir(op.Name)
	_, id, err := checkNode(dir, true, p.mount)
	if err != nil || id != op.Old.ID {
		return stale()
	}
	if _, err = os.Lstat(filepath.Join(dir, lockFile)); !os.IsNotExist(err) {
		return stale()
	}
	_, err = os.Lstat(filepath.Join(dir, scanFile))
	if (err == nil) != op.Old.Auto || err != nil && !os.IsNotExist(err) {
		return stale()
	}
	return nil
}

func (p *Projects) restoreUploads() error {
	dirs, err := os.ReadDir(p.private)
	if err != nil {
		return err
	}
	for _, entry := range dirs {
		if !strings.HasPrefix(entry.Name(), "upload-") || !entry.IsDir() {
			continue
		}
		id := strings.TrimPrefix(entry.Name(), "upload-")
		if _, err = uuid.Parse(id); err != nil {
			continue
		}
		dir := filepath.Join(p.private, entry.Name())
		if _, _, err = checkNode(dir, true, p.mount); err != nil {
			return err
		}
		record := filepath.Join(dir, "record.json")
		ownerFile := filepath.Join(dir, "owner.json")
		var owner uploadOwner
		if _, _, err = checkNode(ownerFile, false, p.mount); err != nil {
			if _, e := os.Lstat(record); os.IsNotExist(err) && os.IsNotExist(e) {
				continue
			}
			return fmt.Errorf("无法核实上传记录归属 %s", id)
		}
		raw, err := os.ReadFile(ownerFile)
		if err != nil || json.Unmarshal(raw, &owner) != nil || owner.ID != id || validateName(owner.Name) != nil {
			return fmt.Errorf("无法核实上传记录归属 %s", id)
		}
		if _, _, err = checkNode(record, false, p.mount); err != nil {
			if os.IsNotExist(err) {
				// A crash before the initial journal or after final cleanup
				// cannot have left any backed-up entries in an empty directory.
				if entries, e := os.ReadDir(dir); e == nil && len(entries) == 1 {
					continue
				}
			}
			p.block(owner.Name)
			continue
		}
		raw, err = os.ReadFile(record)
		op := uploadRecord{dir: dir}
		if err != nil || json.Unmarshal(raw, &op) != nil || op.ID != id || op.Name != owner.Name || op.Identity != owner.Identity {
			p.block(owner.Name)
			continue
		}
		sum := op.Checksum
		op.Checksum = ""
		if sum != fingerprint(op) {
			p.block(op.Name)
			continue
		}
		op.Checksum = sum
		if err = p.recoverUpload(&op); err != nil {
			p.block(op.Name)
		}
	}
	return nil
}

func (p *Projects) recoverUpload(op *uploadRecord) error {
	if _, id, err := checkNode(op.dir, true, p.mount); err != nil || id != op.Identity {
		return stale()
	}
	switch op.Phase {
	case "replacing", "restoring":
		if err := p.rollback(op); err != nil {
			return err
		}
	case "committed":
		installed, err := p.readTree(context.Background(), p.dir(op.Name), working, "")
		if err != nil || installed.Locked || !slices.Equal(installed.Entries, op.New.Entries) {
			return stale()
		}
		if op.Old.ID == "" {
			if _, e := os.Lstat(filepath.Join(p.dir(op.Name), historyDir)); !os.IsNotExist(e) {
				return stale()
			}
			if fingerprint(installed) != fingerprint(op.New) {
				return stale()
			}
		} else {
			if err = p.checkOriginal(op); err != nil {
				return err
			}
			h, err := p.history(context.Background(), op.Name)
			if err != nil || fingerprint(h) != op.History {
				return stale()
			}
		}
	case "receiving", "prepared", "restored":
	default:
		return os.ErrInvalid
	}
	// Validate both trees before removing either. A previous cleanup may
	// have stopped halfway, so each surviving entry must be a known subset.
	var paths []string
	for _, part := range []string{"old", "new"} {
		path := filepath.Join(op.dir, part)
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			continue
		}
		kind := business
		identity := op.BackupID
		var allowed []Entry
		if part == "old" && op.Phase == "committed" {
			allowed = op.Old.Entries
		}
		if part == "new" {
			identity = op.New.ID
			if op.Old.ID == "" {
				if _, e := os.Lstat(filepath.Join(path, historyDir)); !os.IsNotExist(e) {
					return stale()
				}
				kind = working
			}
			if op.Phase != "committed" {
				allowed = op.New.Entries
			}
		}
		tree, err := p.readTree(context.Background(), path, kind, "")
		if err != nil || tree.Locked || (tree.ID != identity && !(part == "old" && op.Phase == "prepared" && len(tree.Entries) == 0)) {
			return stale()
		}
		known := map[string]Entry{}
		for _, entry := range allowed {
			known[entry.Path] = entry
		}
		if op.Phase == "receiving" && part == "new" {
			for _, entry := range op.Plan {
				known[entry.Path] = Entry{Path: entry.Path, Type: entry.Type}
			}
		}
		for _, entry := range tree.Entries {
			want, ok := known[entry.Path]
			if !ok || want.Type != entry.Type || (op.Phase != "receiving" && entry != want) {
				return stale()
			}
		}
		paths = append(paths, path)
	}
	for _, path := range paths {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	if err := syncDirectory(op.dir); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(op.dir, "record.json")); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(op.dir, "owner.json")); err != nil {
		return err
	}
	if err := os.Remove(op.dir); err != nil {
		return err
	}
	return syncDirectory(p.private)
}

// Verify the entire interrupted replacement before writing the journal or
// moving the first entry. A later backup may be missing even when the last
// installation is intact. A pending rename can be on either side.
func (p *Projects) checkReplacement(ctx context.Context, op *uploadRecord) error {
	root := p.dir(op.Name)
	oldDir, newDir := filepath.Join(op.dir, "old"), filepath.Join(op.dir, "new")
	for dir, id := range map[string]string{oldDir: op.BackupID, newDir: op.New.ID} {
		if _, found, err := checkNode(dir, true, p.mount); err != nil || found != id {
			return stale()
		}
	}
	expected := map[string]Entry{}
	locations := map[string]string{}
	for _, m := range op.Moves {
		src, dst, err := p.movePaths(op, m)
		if err != nil {
			return err
		}
		id, _, err := fileIdentity(src)
		at := src
		if err != nil || id != m.ID {
			id, _, err = fileIdentity(dst)
			if err != nil || id != m.ID || m.State == "" || m.State == "restored" {
				return stale()
			}
			at = dst
		} else if m.State == "moved" {
			return stale()
		}
		locations[src] = filepath.Dir(at)
	}
	for dir, entries := range map[string][]Entry{root: op.Old.Entries, newDir: op.New.Entries} {
		for _, e := range entries {
			top, _, _ := strings.Cut(e.Path, "/")
			location, ok := locations[filepath.Join(dir, top)]
			if !ok {
				return stale()
			}
			name := filepath.Join(location, e.Path)
			if _, duplicate := expected[name]; duplicate {
				return stale()
			}
			expected[name] = e
		}
	}
	for dir, id := range map[string]string{root: op.Old.ID, oldDir: op.BackupID, newDir: op.New.ID} {
		kind := business
		if dir == root {
			kind = working
		}
		actual, err := p.readTree(ctx, dir, kind, "")
		if err != nil || actual.ID != id || actual.Locked {
			return stale()
		}
		for _, e := range actual.Entries {
			name := filepath.Join(dir, e.Path)
			if expected[name] != e {
				return stale()
			}
			delete(expected, name)
		}
	}
	if len(expected) != 0 {
		return stale()
	}
	return nil
}

func (p *Projects) rollback(op *uploadRecord) error {
	ctx := context.Background()
	root := p.dir(op.Name)
	if op.Old.ID != "" {
		if err := p.checkOriginal(op); err != nil {
			return err
		}
		h, err := p.history(ctx, op.Name)
		if err != nil || fingerprint(h) != op.History {
			return stale()
		}
		if err = p.checkReplacement(ctx, op); err != nil {
			return err
		}
	}
	if err := op.save("restoring"); err != nil {
		return err
	}
	for i := len(op.Moves) - 1; i >= 0; i-- {
		m := op.Moves[i]
		if m.State == "" || m.State == "restored" {
			continue
		}
		src, dst, err := p.movePaths(op, m)
		if err != nil {
			return err
		}
		if id, _, e := fileIdentity(src); e == nil && id == m.ID {
			if _, e = os.Lstat(dst); !os.IsNotExist(e) {
				return stale()
			}
		} else {
			if _, e = os.Lstat(src); !os.IsNotExist(e) {
				return stale()
			}
			id, mount, e := fileIdentity(dst)
			if e != nil || id != m.ID || mount != p.mount {
				return stale()
			}
			if m.Direction == "create" {
				if _, e := os.Lstat(filepath.Join(dst, historyDir)); !os.IsNotExist(e) {
					return stale()
				}
				t, e := p.readTree(ctx, dst, working, "")
				if e != nil || fingerprint(t) != fingerprint(op.New) {
					return stale()
				}
			} else {
				if err = p.checkOriginal(op); err != nil {
					return err
				}
				entries := op.New.Entries
				if m.Direction == "backup" {
					entries = op.Old.Entries
				}
				if err = p.verifyMove(ctx, dst, m.Path, entries); err != nil {
					return err
				}
			}
			op.Moves[i].State = "restoring"
			if err = op.save("restoring"); err != nil {
				return err
			}
			if err = durableMove(dst, src); err != nil {
				return err
			}
		}
		op.Moves[i].State = "restored"
		if err = op.save("restoring"); err != nil {
			return err
		}
	}
	if op.Old.ID != "" {
		t, err := p.readTree(ctx, root, working, "")
		if err != nil || fingerprint(t) != fingerprint(op.Old) {
			return stale()
		}
	}
	return op.save("restored")
}
func (p *Projects) verifyMove(ctx context.Context, dst, top string, entries []Entry) error {
	data, err := p.readTree(ctx, filepath.Dir(dst), working, "")
	if err != nil {
		return err
	}
	filter := func(entries []Entry) []Entry {
		var result []Entry
		for _, e := range entries {
			if e.Path == top || strings.HasPrefix(e.Path, top+"/") {
				result = append(result, e)
			}
		}
		return result
	}
	expected := filter(entries)
	if len(expected) == 0 || !slices.Equal(expected, filter(data.Entries)) {
		return stale()
	}
	return nil
}
