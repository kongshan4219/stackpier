package artifact

import (
	"context"
	"crypto/hmac"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/kongshan4219/stackpier/internal/apperr"
)

const maxTextBytes = 256 << 10

type ProjectFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Token   string `json:"edit_token"`
}

func (p *Projects) editableProject(ctx context.Context, name string) (Project, error) {
	item, _, err := p.project(ctx, name)
	if err != nil {
		return item, err
	}
	if item.Missing {
		return item, missingProject()
	}
	if item.Locked {
		return item, conflict("locked")
	}
	if item.Problem != "" {
		return item, conflict(item.Problem)
	}
	return item, nil
}

type ProjectFiles struct {
	Paths       []string
	Directories []string
}

func (p *Projects) Files(ctx context.Context, name string) (*ProjectFiles, error) {
	release, err := p.acquire(name)
	if err != nil {
		return nil, err
	}
	defer release()
	if _, err = p.editableProject(ctx, name); err != nil {
		return nil, err
	}
	t, err := p.readTree(ctx, p.dir(name), listing, "")
	if err != nil {
		return nil, err
	}
	if t.Locked {
		return nil, conflict("locked")
	}
	files := &ProjectFiles{Paths: []string{}, Directories: []string{}}
	for _, e := range t.Entries {
		if e.Type == "file" {
			files.Paths = append(files.Paths, e.Path)
		} else if e.Type == "directory" {
			files.Directories = append(files.Directories, e.Path)
		}
	}
	return files, nil
}

func checkText(s string) error {
	if len(s) > maxTextBytes {
		return apperr.New(413, apperr.CodePayloadTooLarge, "文件超过 256 KiB，无法在线编辑", map[string]int{"max_bytes": maxTextBytes})
	}
	if !utf8.ValidString(s) || strings.IndexFunc(s, func(r rune) bool {
		return r == 127 || r < 32 && r != '\t' && r != '\n' && r != '\r'
	}) >= 0 {
		return apperr.New(400, apperr.CodeValidationError, "只能编辑 UTF-8 文本文件", map[string]string{"reason": "not_text"})
	}
	return nil
}

type editTarget struct {
	parent, file                   os.FileInfo
	projectID, directoryID, fileID string
}

// Verify each component, including the spelling on case-insensitive Windows
// volumes where short names can otherwise alias a reserved entry.
func (p *Projects) resolveEntry(item Project, path string, directory bool) (editTarget, error) {
	target := editTarget{projectID: item.ID}
	dir := p.dir(item.Name)
	var err error
	target.file, target.directoryID, err = checkNode(dir, true, p.mount)
	if err != nil {
		return target, err
	}
	if path == "." {
		return target, nil
	}
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if runtime.GOOS == "windows" {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return target, err
			}
			if !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == part }) {
				return target, missingProject()
			}
		}
		dir = filepath.Join(dir, part)
		target.parent = target.file
		target.file, target.fileID, err = checkNode(dir, directory || i < len(parts)-1, p.mount)
		if err != nil {
			return target, err
		}
	}
	return target, nil
}

func (p *Projects) editToken(name, path, content string, target editTarget) string {
	return p.sign("edit", name, fingerprint([]string{
		target.projectID, target.directoryID, path, target.fileID, checksum([]byte(content)),
	}))
}

func (p *Projects) ReadFile(ctx context.Context, name, path string) (ProjectFile, error) {
	release, err := p.acquire(name)
	if err != nil {
		return ProjectFile{}, err
	}
	defer release()
	file, _, err := p.readText(ctx, name, path)
	return file, err
}

// The caller holds the same per-template gate used for scans and uploads.
func (p *Projects) readText(ctx context.Context, name, path string) (ProjectFile, editTarget, error) {
	var file ProjectFile
	var target editTarget
	if err := validatePath(path); err != nil {
		return file, target, err
	}
	item, err := p.editableProject(ctx, name)
	if err != nil {
		return file, target, err
	}
	target, err = p.resolveEntry(item, path, false)
	if errors.Is(err, os.ErrNotExist) {
		return file, target, missingProject()
	}
	if err != nil {
		return file, target, err
	}
	f, err := os.OpenInRoot(p.dir(name), filepath.FromSlash(path))
	if err != nil {
		return file, target, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(target.file, actual) {
		return file, target, conflict("file_changed")
	}
	if err = checkSingleLink(f); err != nil {
		return file, target, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxTextBytes+1))
	if err != nil {
		return file, target, err
	}
	content := string(data)
	if err = checkText(content); err != nil {
		return file, target, err
	}
	after, err := f.Stat()
	if err != nil || actual.Size() != int64(len(data)) || !actual.ModTime().Equal(after.ModTime()) {
		return file, target, conflict("file_changed")
	}
	return ProjectFile{path, content, p.editToken(name, path, content, target)}, target, nil
}

func (p *Projects) SaveFile(ctx context.Context, name string, input ProjectFile) (ProjectFile, error) {
	var empty ProjectFile
	if input.Token == "" {
		return empty, invalid("missing_token", "edit_token")
	}
	if err := checkText(input.Content); err != nil {
		return empty, err
	}
	release, err := p.acquire(name)
	if err != nil {
		return empty, err
	}
	defer release()

	current, target, err := p.readText(ctx, name, input.Path)
	if err != nil {
		return empty, err
	}
	if !hmac.Equal([]byte(current.Token), []byte(input.Token)) {
		return empty, conflict("file_changed")
	}
	if current.Content == input.Content {
		return current, nil
	}

	// Stage outside the working tree so even an interrupted write cannot
	// introduce a business file into a future scan.
	tmp, err := os.CreateTemp(p.private, "edit-*")
	if err != nil {
		return empty, err
	}
	defer os.Remove(tmp.Name())
	mode := target.file.Mode().Perm()
	if _, err = tmp.WriteString(input.Content); err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return empty, err
	}
	// A same-volume rename preserves the staged file's identity. Prepare the
	// new token before commit so we never report a failed read after saving.
	_, target.fileID, err = checkNode(tmp.Name(), false, p.mount)
	if err != nil {
		return empty, err
	}
	next := p.editToken(name, input.Path, input.Content, target)
	rel := filepath.FromSlash(input.Path)
	parent, err := os.OpenInRoot(p.dir(name), filepath.Dir(rel))
	if err != nil {
		return empty, err
	}
	defer parent.Close()
	info, err := parent.Stat()
	if err != nil || !os.SameFile(info, target.parent) {
		return empty, conflict("file_changed")
	}
	// A local writer need not hold the platform gate. Recheck after staging.
	current, checked, err := p.readText(ctx, name, input.Path)
	if err != nil {
		return empty, err
	}
	if current.Token != input.Token || mode != checked.file.Mode().Perm() || !os.SameFile(info, checked.parent) {
		return empty, conflict("file_changed")
	}
	if err = replaceFile(tmp.Name(), parent, filepath.Base(rel)); err != nil {
		return empty, err
	}
	input.Token = next
	return input, nil
}
