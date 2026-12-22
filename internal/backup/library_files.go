package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

type volumeInfo struct {
	Free                                int64
	Identity, Mount, Device, Filesystem string
}

// The entire path is checked before opening. OpenInRoot also confines
// resolution when a parent is replaced between the stat and open calls.
func privatePath(dir, rel string) (string, error) {
	if !filepath.IsLocal(rel) {
		return "", os.ErrInvalid
	}
	name := filepath.Join(dir, rel)
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", err
	}
	if resolved != name {
		return "", os.ErrInvalid
	}
	return name, nil
}

func openPrivate(dir, rel string) (*os.File, error) {
	name, err := privatePath(dir, rel)
	if err != nil {
		return nil, err
	}
	before, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	if !samePrivateMount(dir, name) {
		return nil, unavailableLibrary("mount_changed")
	}
	f, err := os.OpenInRoot(dir, filepath.FromSlash(rel))
	if err != nil {
		return nil, err
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(before, actual) || !singlePrivateLink(f) {
		f.Close()
		return nil, os.ErrInvalid
	}
	return f, nil
}

func readPrivate(dir, rel string, max int64) ([]byte, error) {
	f, err := openPrivate(dir, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() > max {
		return nil, os.ErrInvalid
	}
	return io.ReadAll(io.LimitReader(f, max))
}

func makePrivateDir(root, rel string) (string, error) {
	if !filepath.IsLocal(rel) {
		return "", os.ErrInvalid
	}
	base, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer base.Close()
	current := "."
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		next := filepath.Join(current, part)
		if err = base.Mkdir(next, 0700); err == nil {
			if err = syncPrivateDir(filepath.Join(root, current)); err != nil {
				return "", err
			}
		} else if !os.IsExist(err) {
			return "", err
		}
		if st, e := base.Lstat(next); e != nil || !st.IsDir() {
			return "", os.ErrInvalid
		}
		if !samePrivateMount(root, filepath.Join(root, next)) {
			return "", unavailableLibrary("mount_changed")
		}
		current = next
	}
	return privatePath(root, current)
}

func removePrivate(root, rel string) error {
	if !filepath.IsLocal(rel) || filepath.Clean(rel) == "." {
		return os.ErrInvalid
	}
	return removePrivateTree(root, filepath.Clean(rel))
}

func writePrivate(dir, rel string, data []byte) error {
	_, err := writeStream(context.Background(), dir, rel, Entry{Size: int64(len(data))}, func(w io.Writer) error { _, e := w.Write(data); return e }, nil)
	return err
}

// replacePrivate atomically writes and replaces an existing metadata file
// (such as store.json during explicit v2 switch).
func replacePrivate(dir, rel string, data []byte) error {
	target, err := privatePath(dir, rel)
	if err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(target), ".replace-"+uuid.NewString())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, wErr := f.Write(data)
	sErr := f.Sync()
	cErr := f.Close()
	if err = errors.Join(wErr, sErr, cErr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err = os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncPrivateDir(filepath.Dir(target))
}

type exactWriter struct {
	ctx       context.Context
	w         io.Writer
	remaining int64
	check     func(int64) error
	failed    error
}

func (w *exactWriter) Write(p []byte) (int, error) {
	if w.failed == nil {
		w.failed = w.ctx.Err()
	}
	if w.failed == nil && int64(len(p)) > w.remaining {
		w.failed = invalidLibrary("size")
	}
	if w.failed == nil && w.check != nil {
		w.failed = w.check(int64(len(p)))
	}
	if w.failed != nil {
		return 0, w.failed
	}
	n, err := w.w.Write(p)
	w.remaining -= int64(n)
	w.failed = err
	return n, err
}

// A short or failed transfer cannot replace an already accepted file.
func writeStream(ctx context.Context, dir, rel string, e Entry, send func(io.Writer) error, check func(int64) error) (string, error) {
	_, err := makePrivateDir(dir, filepath.Dir(rel))
	if err != nil {
		return "", err
	}
	// Temporary names are always siblings of the payload tree. A crash can
	// never leave an unregistered file among user-controlled entry names.
	tmp := filepath.Join(dir, ".writing-"+uuid.NewString())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp)
	h := sha256.New()
	w := &exactWriter{ctx: ctx, w: io.MultiWriter(f, h), remaining: e.Size, check: check}
	err = send(w)
	if err == nil {
		err = w.failed
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if err == nil && (w.remaining != 0 || e.SHA256 != "" && e.SHA256 != digest) {
		err = incompatibleLibrary("source_unverified")
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = movePrivate(tmp, filepath.Join(dir, rel))
	}
	return digest, err
}
