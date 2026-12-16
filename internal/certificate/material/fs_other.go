//go:build !linux

package material

import (
	"os"
	"path/filepath"
)

func openData(path string) (*os.File, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return nil, ErrConflict
	}
	return os.Open(path)
}
func ensureData(path string) error { return os.MkdirAll(path, 0700) }

// Non-Linux builds support credentials and isolated tests only. Never emulate
// an exchange by moving the old directory aside on a production system.
func switchDir(*directory, string, *directory, string, bool) error { return ErrUnsupported }

func renameKey(d *directory, from, to string) error {
	return os.Rename(filepath.Join(d.Name(), from), filepath.Join(d.Name(), to))
}
func snapshotOwner(*os.File) (owner, error)  { return owner{}, nil }
func (d *directory) sync() error             { return nil }
func (d *directory) mkdir(name string) error { return os.Mkdir(filepath.Join(d.Name(), name), 0700) }
func (d *directory) unlink(name string, _ bool) error {
	return os.Remove(filepath.Join(d.Name(), name))
}
func (d *directory) open(name string, flags int, isDir bool) (*os.File, error) {
	path := filepath.Join(d.Name(), name)
	if flags&os.O_CREATE == 0 {
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 || info.IsDir() != isDir {
			return nil, ErrConflict
		}
	}
	return os.OpenFile(path, flags, 0600)
}
