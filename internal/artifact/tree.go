package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

const (
	historyDir   = ".history"
	scanFile     = ".stackpier-scan"
	lockFile     = ".stackpier-lock"
	manifestFile = "version.json"
	prunedFile   = ".pruned"
)

type Entry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	Mode uint32 `json:"mode"`
	SHA  string `json:"sha256,omitempty"`
}
type Version struct {
	TemplateID string  `json:"template_id,omitempty"`
	Name       string  `json:"template_name"`
	Number     int64   `json:"version"`
	Previous   *int64  `json:"previous_version"`
	Entries    []Entry `json:"entries"`
}
type tree struct {
	ID                   string
	Entries              []Entry
	Auto, Locked, Pruned bool
	Bytes                int64
}

func invalid(reason, path string) error {
	msg := "项目目录或请求字段不符合要求"
	if reason == "reserved_name" {
		msg = "目录包含平台保留内容，请移除后重新上传"
	}
	return apperr.New(400, apperr.CodeValidationError, msg, map[string]string{"reason": reason, "path": path})
}
func conflict(reason string) error {
	return apperr.New(409, apperr.CodeConflict, "当前模板无法执行此操作", map[string]string{"reason": reason})
}
func missingProject() error {
	return apperr.New(404, apperr.CodeNotFound, "项目模板、版本或操作不存在", nil)
}
func stale() error {
	return apperr.New(409, apperr.CodeConflict, "预览已失效，请重新检查", map[string]string{"reason": "preview_stale", "action": "preview_again"})
}

func reserved(name string) bool {
	if runtime.GOOS == "windows" {
		name = strings.ToLower(name)
	}
	switch name {
	case historyDir, scanFile, lockFile, manifestFile, prunedFile:
		return true
	}
	return false
}
func validComponent(name string) bool {
	return utf8.ValidString(name) && strings.TrimSpace(name) != "" && filepath.IsLocal(name) && name != "." && name != ".." && !strings.ContainsAny(name, "/\\:") && strings.IndexFunc(name, unicode.IsControl) < 0 && (runtime.GOOS != "windows" || !strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " "))
}
func validatePath(name string) error {
	for _, part := range strings.Split(name, "/") {
		if !validComponent(part) {
			return invalid("invalid_path", name)
		}
		if reserved(part) {
			return invalid("reserved_name", name)
		}
	}
	return nil
}
func validateName(name string) error {
	if !validComponent(name) || reserved(name) {
		return invalid("invalid_name", name)
	}
	return nil
}
func checksum(data []byte) string  { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
func fingerprint(value any) string { data, _ := json.Marshal(value); return checksum(data) }
func hasFiles(entries []Entry) bool {
	return slices.ContainsFunc(entries, func(e Entry) bool { return e.Type == "file" })
}
func equalContent(a, b []Entry) bool {
	return slices.EqualFunc(a, b, func(x, y Entry) bool { return x.Path == y.Path && x.Type == y.Type && x.SHA == y.SHA })
}
func checkNode(name string, dir bool, mount uint64) (os.FileInfo, string, error) {
	st, err := os.Lstat(name)
	if err != nil {
		return nil, "", err
	}
	if st.IsDir() != dir || !dir && !st.Mode().IsRegular() {
		return nil, "", invalid("unsafe_entry", filepath.Base(name))
	}
	id, m, err := fileIdentity(name)
	if err != nil {
		return nil, "", err
	}
	if mount != m {
		return nil, "", invalid("mount_boundary", filepath.Base(name))
	}
	return st, id, nil
}

type treeKind int

const (
	business treeKind = iota
	working
	snapshot
	listing // Working paths only, without reading file contents.
)

// readTree enumerates only verified regular files and directories. If dst is
// given, hash the exact stream written to the private snapshot.
func (p *Projects) readTree(ctx context.Context, base string, kind treeKind, dst string) (tree, error) {
	p.treeWalks.Add(1)
	var t tree
	_, id, err := checkNode(base, true, p.mount)
	if err != nil {
		return t, err
	}
	t.ID = id
	root, err := os.OpenRoot(base)
	if err != nil {
		return t, err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		name := filepath.Join(base, filepath.FromSlash(path))
		st, _, err := checkNode(name, d.IsDir(), p.mount)
		if err != nil {
			return err
		}
		if (kind == working || kind == listing) && path == historyDir && d.IsDir() {
			return fs.SkipDir
		}
		if !d.IsDir() {
			t.Bytes += st.Size()
			if kind == working || kind == listing {
				switch path {
				case scanFile:
					t.Auto = true
					return nil
				case lockFile:
					t.Locked = true
					return nil
				}
			}
			if kind == snapshot {
				switch path {
				case manifestFile:
					return nil
				case prunedFile:
					if st.Size() != 0 {
						return conflict("snapshot_damaged")
					}
					t.Pruned = true
					return nil
				}
			}
		}
		if err = validatePath(path); err != nil {
			return err
		}
		e := Entry{Path: path, Mode: uint32(st.Mode().Perm()), Type: "directory"}
		if runtime.GOOS == "windows" {
			// Windows exposes synthetic Unix modes. Use the portable upload defaults.
			e.Mode = 0644
			if d.IsDir() {
				e.Mode = 0755
			}
			if st.Mode().Perm()&0200 == 0 {
				e.Mode &^= 0222
			}
		}
		target := ""
		if dst != "" {
			target = filepath.Join(dst, filepath.FromSlash(path))
		}
		if d.IsDir() {
			if target != "" {
				if err = os.Mkdir(target, 0700); err != nil {
					return err
				}
			}
		} else {
			e.Type = "file"
			if kind == listing {
				t.Entries = append(t.Entries, e)
				return nil
			}
			if kind == snapshot {
				p.snapshotBodyReads.Add(1)
			}
			f, err := root.Open(filepath.FromSlash(path))
			if err != nil {
				return err
			}
			defer f.Close()
			actual, err := f.Stat()
			if err != nil || !os.SameFile(actual, st) {
				return conflict("content_changed")
			}
			hash := sha256.New()
			var w io.Writer = hash
			var out *os.File
			if target != "" {
				out, err = os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
				if err != nil {
					return err
				}
				defer out.Close()
				w = io.MultiWriter(hash, out)
			}
			n, err := io.Copy(w, f)
			if err != nil {
				return err
			}
			after, err := f.Stat()
			if err != nil || n != st.Size() || !st.ModTime().Equal(after.ModTime()) {
				return conflict("content_changed")
			}
			if out != nil {
				if err = out.Chmod(st.Mode().Perm()); err != nil {
					return err
				}
				if err = out.Sync(); err != nil {
					return err
				}
			}
			e.SHA = hex.EncodeToString(hash.Sum(nil))
		}
		t.Entries = append(t.Entries, e)
		return nil
	})
	if err != nil {
		return t, err
	}
	if dst != "" {
		for i := len(t.Entries) - 1; i >= 0; i-- {
			e := t.Entries[i]
			if e.Type != "directory" {
				continue
			}
			dir := filepath.Join(dst, filepath.FromSlash(e.Path))
			if err = os.Chmod(dir, os.FileMode(e.Mode)); err != nil {
				return t, err
			}
			if err = syncDirectory(dir); err != nil {
				return t, err
			}
		}
	}
	return t, nil
}
func atomicJSON(name string, v any) error {
	dir := filepath.Dir(name)
	tmp, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = json.NewEncoder(tmp).Encode(v); err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), name); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func durableMove(src, dst string) error {
	if err := moveExclusive(src, dst); err != nil {
		return fmt.Errorf("move entry: %w", err)
	}
	return errors.Join(syncDirectory(filepath.Dir(src)), syncDirectory(filepath.Dir(dst)))
}
