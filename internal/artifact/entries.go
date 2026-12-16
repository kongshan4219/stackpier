package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type EntryChange struct {
	Action string `json:"action"`
	Path   string `json:"path"`
	Type   string `json:"type"`
	Name   string `json:"new_name,omitempty"`
	Token  string `json:"entry_token,omitempty"`
}
type EntryPreview struct {
	Token string `json:"entry_token,omitempty"`
	Count int    `json:"count"`
}

// New content is assembled outside the template and published with one
// non-replacing move. Scans can never see an incomplete upload.
func (p *Projects) addEntry(ctx context.Context, ref, parent, name string, prepare func(string) error) error {
	if parent != "." {
		if err := validatePath(parent); err != nil {
			return err
		}
	}
	if err := validateName(name); err != nil {
		return err
	}
	release, err := p.acquire(ref)
	if err != nil {
		return err
	}
	defer release()
	item, err := p.editableProject(ctx, ref)
	if err != nil {
		return err
	}
	before, err := p.resolveEntry(item, parent, true)
	if err != nil {
		return err
	}
	dst := filepath.Join(p.dir(ref), filepath.FromSlash(parent), name)
	if _, err = os.Lstat(dst); err == nil {
		return conflict("entry_exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	stage, err := os.MkdirTemp(p.private, "entry-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err = prepare(stage); err != nil {
		return err
	}
	item, err = p.editableProject(ctx, ref)
	if err != nil {
		return err
	}
	after, err := p.resolveEntry(item, parent, true)
	if err != nil || before.fileID != after.fileID || before.directoryID != after.directoryID {
		return stale()
	}
	return publishEntry(ctx, filepath.Dir(dst), after.file, filepath.Join(stage, name), name)
}

// Relative names refer to the verified working directory. Only the private
// staging or trash side of a move can be an absolute path.
func publishEntry(ctx context.Context, dir string, expected os.FileInfo, src, dst string) error {
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	st, err := parent.Stat()
	if err != nil || !os.SameFile(st, expected) {
		return stale()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := moveEntry(parent, src, dst); err != nil {
		if errors.Is(err, os.ErrExist) {
			return conflict("entry_exists")
		}
		return err
	}
	return syncDirectory(dir)
}

func (p *Projects) UploadEntry(ctx context.Context, ref, parent string, reader *multipart.Reader) error {
	part, err := reader.NextRawPart()
	if err != nil || part.FormName() != "manifest" || part.FileName() != "" {
		return invalid("manifest_required", "manifest")
	}
	var manifest struct {
		Entries []uploadEntry `json:"entries"`
	}
	limited := &io.LimitedReader{R: part, N: 16 << 20}
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()
	if dec.Decode(&manifest) != nil || dec.Decode(new(any)) != io.EOF || limited.N == 0 || len(manifest.Entries) == 0 {
		return invalid("invalid_manifest", "manifest")
	}
	m := uploadManifest{Entries: manifest.Entries}
	files, err := m.validateEntries(true)
	if err != nil {
		return err
	}
	name := m.Entries[0].Path
	if err = validateName(name); err != nil {
		return err
	}
	for _, entry := range m.Entries[1:] {
		if !strings.HasPrefix(entry.Path, name+"/") {
			return invalid("invalid_path", entry.Path)
		}
	}
	return p.addEntry(ctx, ref, parent, name, func(stage string) error {
		return p.receive(ctx, reader, m, stage, files)
	})
}

func (p *Projects) ChangeEntry(ctx context.Context, ref string, in EntryChange) (EntryPreview, error) {
	var out EntryPreview
	if err := validatePath(in.Path); err != nil {
		return out, err
	}
	directory := in.Type == "directory"
	if !directory && in.Type != "file" {
		return out, invalid("invalid_type", "type")
	}
	switch in.Action {
	case "create":
		return out, p.addEntry(ctx, ref, path.Dir(in.Path), path.Base(in.Path), func(stage string) error {
			dst := filepath.Join(stage, path.Base(in.Path))
			if directory {
				if err := os.Mkdir(dst, 0755); err != nil {
					return err
				}
				return os.Chmod(dst, 0755)
			}
			if err := os.WriteFile(dst, nil, 0644); err != nil {
				return err
			}
			return os.Chmod(dst, 0644)
		})
	case "rename":
		if err := validateName(in.Name); err != nil {
			return out, err
		}
	case "preview", "delete":
	default:
		return out, invalid("invalid_action", "action")
	}
	release, err := p.acquire(ref)
	if err != nil {
		return out, err
	}
	defer release()
	item, err := p.editableProject(ctx, ref)
	if err != nil {
		return out, err
	}
	target, err := p.resolveEntry(item, in.Path, directory)
	if err != nil {
		return out, err
	}
	src := filepath.Join(p.dir(ref), filepath.FromSlash(in.Path))
	var digest string
	if directory {
		content, err := p.readTree(ctx, src, business, "")
		if err != nil {
			return out, err
		}
		out.Count = len(content.Entries)
		digest = fingerprint(content.Entries)
	} else {
		digest, err = entryDigest(p.dir(ref), in.Path, target.file)
		if err != nil {
			return out, err
		}
	}
	out.Token = p.sign("entry", ref, fingerprint([]string{item.ID, target.directoryID, in.Path, in.Type, target.fileID, digest}))
	if in.Action == "preview" {
		return out, nil
	}
	if err = p.verify("entry", ref, in.Token, out.Token); err != nil {
		return EntryPreview{}, err
	}
	item, err = p.editableProject(ctx, ref)
	if err != nil {
		return EntryPreview{}, err
	}
	current, err := p.resolveEntry(item, in.Path, directory)
	if err != nil || current.directoryID != target.directoryID || current.fileID != target.fileID || !os.SameFile(current.parent, target.parent) {
		return EntryPreview{}, stale()
	}
	if in.Action == "rename" {
		return EntryPreview{}, publishEntry(ctx, filepath.Dir(src), target.parent, filepath.Base(src), in.Name)
	}
	// Detach the whole subtree before removing it, keeping partial deletions
	// out of the working directory even if the service is interrupted.
	trash, err := os.MkdirTemp(p.private, "deleted-*")
	if err != nil {
		return EntryPreview{}, err
	}
	defer os.RemoveAll(trash)
	return EntryPreview{}, publishEntry(ctx, filepath.Dir(src), target.parent, filepath.Base(src), filepath.Join(trash, "entry"))
}

func entryDigest(root, rel string, expected os.FileInfo) (string, error) {
	f, err := os.OpenInRoot(root, filepath.FromSlash(rel))
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err = checkSingleLink(f); err != nil {
		return "", err
	}
	hash := sha256.New()
	n, err := io.Copy(hash, f)
	if err != nil {
		return "", err
	}
	st, err := f.Stat()
	if err != nil || !os.SameFile(st, expected) || n != expected.Size() || !st.ModTime().Equal(expected.ModTime()) {
		return "", stale()
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}
