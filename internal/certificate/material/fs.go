package material

import (
	"errors"
	"io"
	"os"
	"strings"

	"github.com/google/uuid"
)

const (
	master   = ".certificate.key"
	accounts = ".accounts"
	history  = ".history"
	staging  = ".staging"
)

func validID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil && u.String() == id
}

// Every operation below is relative to an already verified directory handle.
// Neither cleanup nor recovery recursively removes arbitrary directory trees.
type directory struct {
	*os.File
	id    string
	owner owner
}
type owner struct{ uid, gid int }

func component(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\:\x00")
}

func (s *Store) root() (*directory, error) {
	if s.data == "" {
		return nil, ErrConflict
	}
	f, err := openData(s.data)
	if err != nil {
		return nil, err
	}
	who := owner{os.Geteuid(), os.Getegid()}
	if s.snapshot {
		who, err = snapshotOwner(f)
		if err != nil {
			f.Close()
			return nil, err
		}
	}
	return checkedDir(f, true, who)
}

func checkedDir(f *os.File, base bool, who owner) (*directory, error) {
	id, err := identity(f, os.ModeDir|0700, base, who)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &directory{f, id, who}, nil
}

func (d *directory) sub(name string, create bool) (*directory, error) {
	if !component(name) {
		return nil, ErrConflict
	}
	if create {
		err := d.mkdir(name)
		if err != nil && !os.IsExist(err) {
			return nil, err
		}
		if err == nil {
			if err = d.sync(); err != nil {
				return nil, err
			}
		}
	}
	f, err := d.open(name, os.O_RDONLY, true)
	if err != nil {
		return nil, err
	}
	return checkedDir(f, false, d.owner)
}

func (s *Store) dir(create bool, names ...string) (*directory, error) {
	d, err := s.root()
	if err != nil {
		return nil, err
	}
	for _, name := range append([]string{"cert"}, names...) {
		next, err := d.sub(name, create)
		d.Close()
		if err != nil {
			return nil, err
		}
		d = next
	}
	return d, nil
}

func (d *directory) read(name string, mode os.FileMode) ([]byte, error) {
	if !component(name) {
		return nil, ErrConflict
	}
	f, err := d.open(name, os.O_RDONLY, false)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err = identity(f, mode, false, d.owner); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, 2*maxInput+1))
	if len(data) > 2*maxInput {
		return nil, ErrInvalid
	}
	return data, err
}

func (d *directory) write(name string, data []byte, mode os.FileMode) error {
	if !component(name) {
		return ErrConflict
	}
	f, err := d.open(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, false)
	if err != nil {
		return err
	}
	if err = f.Chmod(mode); err == nil {
		_, err = identity(f, mode, false, d.owner)
	}
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		_ = d.unlink(name, false)
		return err
	}
	return d.sync()
}

func (d *directory) names() ([]string, error) {
	f, err := d.open(".", os.O_RDONLY, true)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

func (d *directory) remove(name string, isDir bool) error {
	if !component(name) {
		return ErrConflict
	}
	if err := d.unlink(name, isDir); err != nil {
		return err
	}
	return d.sync()
}

func (s *Store) probe() error {
	parent, err := s.dir(false, staging)
	if err != nil {
		return err
	}
	defer parent.Close()
	op, d, err := s.reserveKey(parent, "probe", uuid.NewString(), "")
	if err != nil {
		return err
	}
	defer s.clearKey(op, nil)
	defer d.Close()
	a, b := "a", "b"
	if err := d.mkdir(a); err != nil {
		return ErrUnsupported
	}
	if err := d.mkdir(b); err != nil {
		return ErrUnsupported
	}
	for _, name := range []string{a, b} {
		child, err := d.sub(name, false)
		if err != nil {
			return ErrUnsupported
		}
		defer child.Close()
		if err = child.write("probe", []byte(op.id), 0600); err != nil {
			return ErrUnsupported
		}
	}
	if err = s.boundary("probe_ready"); err != nil {
		return err
	}
	if err := s.switchDir(d, a, d, b, true); err != nil {
		return ErrUnsupported
	}
	if err := s.switchDir(d, a, d, b, false); !errors.Is(err, os.ErrExist) {
		return ErrUnsupported
	}
	return nil
}
