package artifact

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// A sidecar stays outside the staged tree, including across the publication
// rename. Only a matching operation, directory identity and path set permit
// disposal. A published directory is never a cleanup target.
type snapshotStage struct {
	ID        string
	Operation string
	Name      string
	Identity  string
	Entries   []Entry
}

func (s snapshotStage) path(p *Projects) string { return filepath.Join(p.private, "snapshot-"+s.ID) }

func (p *Projects) prepareSnapshot(name, operation string, entries []Entry) (snapshotStage, error) {
	s := snapshotStage{ID: uuid.NewString(), Name: name, Operation: operation, Entries: entries}
	dir := s.path(p)
	if err := os.Mkdir(dir, 0700); err != nil {
		return s, err
	}
	_, id, err := checkNode(dir, true, p.mount)
	if err != nil {
		return s, err
	}
	s.Identity = id
	if err = atomicJSON(dir+".json", s); err != nil {
		_ = os.Remove(dir)
	}
	return s, err
}

func (p *Projects) discardSnapshot(s snapshotStage) error {
	dir := s.path(p)
	_, id, err := checkNode(dir, true, p.mount)
	if err == nil {
		if id != s.Identity {
			return stale()
		}
		allowed := map[string]bool{manifestFile: false}
		for _, e := range s.Entries {
			allowed[e.Path] = e.Type == "directory"
		}
		err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || dir == path {
				return err
			}
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			folder, ok := allowed[filepath.ToSlash(rel)]
			if !ok || folder != d.IsDir() {
				return stale()
			}
			_, _, err = checkNode(path, folder, p.mount)
			return err
		})
		if err != nil {
			return err
		}
		if err = os.RemoveAll(dir); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = os.Remove(dir + ".json"); err != nil {
		return err
	}
	return syncDirectory(p.private)
}

func (p *Projects) restoreSnapshots() error {
	entries, err := os.ReadDir(p.private)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "snapshot-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		file := filepath.Join(p.private, entry.Name())
		if _, _, err = checkNode(file, false, p.mount); err != nil {
			continue
		}
		var s snapshotStage
		raw, e := os.ReadFile(file)
		if e != nil || json.Unmarshal(raw, &s) != nil || uuid.Validate(s.ID) != nil || uuid.Validate(s.Operation) != nil ||
			validateName(s.Name) != nil || s.path(p)+".json" != file {
			continue
		}
		// Unknown or altered contents remain in private storage for inspection.
		_ = p.discardSnapshot(s)
	}
	return nil
}
