package material

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"
)

// A fingerprint covers the directory identity and every expected file.
// A replacement with byte-for-byte copies is still a different directory.
type fingerprint struct {
	ID     string
	Hashes map[string]string
}

func mark(id string, f files) fingerprint {
	hashes := map[string]string{}
	for name, data := range f {
		hashes[name] = digest(data)
	}
	return fingerprint{id, hashes}
}

func mode(name string) os.FileMode {
	switch name {
	case fullName, leafName, chainName:
		return 0644
	default:
		return 0600
	}
}

func (fp fingerprint) check(d *directory, partial bool) (files, error) {
	if fp.ID == "" || d.id != fp.ID {
		return nil, ErrConflict
	}
	names, err := d.names()
	if err != nil {
		return nil, err
	}
	if !partial && len(names) != len(fp.Hashes) {
		return nil, ErrConflict
	}
	actual := files{}
	for _, name := range names {
		want, ok := fp.Hashes[name]
		if !ok {
			return nil, ErrConflict
		}
		data, err := d.read(name, mode(name))
		if err != nil || digest(data) != want {
			return nil, ErrConflict
		}
		actual[name] = data
	}
	return actual, nil
}

func (fp fingerprint) match(parent *directory, name string) bool {
	d, err := parent.sub(name, false)
	if fp.ID == "" {
		if err == nil {
			d.Close()
		}
		return errors.Is(err, os.ErrNotExist)
	}
	if err != nil {
		return false
	}
	defer d.Close()
	_, err = fp.check(d, false)
	return err == nil
}

func (fp fingerprint) fill(d *directory, want files) error {
	present, err := fp.check(d, true)
	if err != nil {
		return err
	}
	for name, data := range want {
		if _, ok := present[name]; ok {
			continue
		}
		if fp.Hashes[name] != digest(data) {
			return ErrConflict
		}
		if err = d.write(name, data, mode(name)); err != nil {
			return err
		}
	}
	_, err = fp.check(d, false)
	return err
}

func (fp fingerprint) clear(parent *directory, name string) error {
	d, err := parent.sub(name, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer d.Close()
	existing, err := fp.check(d, true)
	if err != nil {
		return err
	}
	for file := range existing {
		if err = d.remove(file, false); err != nil {
			return err
		}
	}
	d.Close()
	return parent.remove(name, true)
}

type record struct {
	Version
	History, Public fingerprint
}

func encode(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func (s *Store) version(ctx context.Context, id, vid string) (record, error) {
	var r record
	var raw, identity, digest string
	err := s.db.QueryRowContext(ctx, "SELECT data_json,digest,identity FROM certificate_versions WHERE certificate_id=? AND id=?", id, vid).Scan(&raw, &digest, &identity)
	if err != nil {
		return r, err
	}
	if json.Unmarshal([]byte(raw), &r) != nil || r.ID != vid || !validID(vid) || !validID(id) {
		return r, ErrConflict
	}
	r.Digest = digest
	r.History.ID = identity
	return r, nil
}

func (s *Store) historical(id string, r record) (files, error) {
	d, err := s.dir(false, history, id, r.ID)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return r.History.check(d, false)
}

func (s *Store) Fullchain(ctx context.Context, id, vid string) ([]byte, error) {
	r, err := s.version(ctx, id, vid)
	if err != nil {
		return nil, err
	}
	f, err := s.historical(id, r)
	if err != nil {
		return nil, err
	}
	return f[fullName], nil
}

func (s *Store) decrypt(id string, r record) (Input, error) {
	f, err := s.historical(id, r)
	if err != nil {
		return Input{}, err
	}
	key, err := s.Open("version", id+"/"+r.ID, f[secretFile])
	if err != nil {
		return Input{}, err
	}
	if digest(slices.Concat(f[fullName], key)) != r.Digest {
		return Input{}, ErrConflict
	}
	return Input{FullchainPEM: string(f[fullName]), PrivateKeyPEM: string(key)}, nil
}

func covers(have, want []string) bool {
	for _, name := range want {
		if slices.Contains(have, name) {
			continue
		}
		if _, rest, ok := strings.Cut(name, "."); ok && !strings.HasPrefix(name, "*.") && slices.Contains(have, "*."+rest) {
			continue
		}
		return false
	}
	return true
}

func (s *Store) restorable(id string, r record, required []string) (files, error) {
	if !covers(r.Domains, required) {
		return nil, ErrInvalid
	}
	input, err := s.decrypt(id, r)
	if err != nil {
		return nil, err
	}
	v, f, err := s.validate(input, r.Domains)
	if err != nil || v.Digest != r.Digest {
		return nil, ErrInvalid
	}
	return f, nil
}

type resource struct {
	directory, current, pending, identity string
	revision, counter                     int
}

func (s *Store) resource(ctx context.Context, id string) (resource, error) {
	var r resource
	err := s.db.QueryRowContext(ctx, `SELECT directory_name,coalesce(current_version_id,''),coalesce(pending_version_id,''),directory_identity,revision,version_counter FROM certificates WHERE id=?`, id).Scan(&r.directory, &r.current, &r.pending, &r.identity, &r.revision, &r.counter)
	return r, err
}

func (s *Store) Inspect(ctx context.Context, id, name string) (string, string, error) {
	if canonical, err := Directory(name, ""); err != nil || name != canonical {
		return "needs_review", "", ErrConflict
	}
	root, err := s.dir(false)
	if err != nil {
		return "needs_review", "", err
	}
	defer root.Close()
	var c resource
	if id != "" {
		c, err = s.resource(ctx, id)
		if err != nil {
			return "needs_review", "", err
		}
		if c.directory != name {
			return "needs_review", "", ErrConflict
		}
	} else {
		var used bool
		if err = s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM certificates WHERE directory_name=?)", name).Scan(&used); err != nil {
			return "needs_review", "", err
		}
		if used {
			return "needs_review", "", ErrConflict
		}
	}
	d, err := root.sub(name, false)
	if errors.Is(err, os.ErrNotExist) {
		if c.current == "" {
			return "unpublished", root.id, nil
		}
		return "missing", "", ErrConflict
	}
	if err != nil {
		return "needs_review", "", ErrConflict
	}
	defer d.Close()
	if c.current == "" || d.id != c.identity {
		return "needs_review", "", ErrConflict
	}
	r, err := s.version(ctx, id, c.current)
	if err != nil {
		return "needs_review", "", err
	}
	r.Public.ID = c.identity
	if _, err = r.Public.check(d, false); err != nil {
		return "mismatch", "", ErrConflict
	}
	return "consistent", root.id + ":" + d.id, nil
}

func (s *Store) records(ctx context.Context, id string) ([]record, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM certificate_versions WHERE certificate_id=? ORDER BY number DESC", id)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var vid string
		if err = rows.Scan(&vid); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, vid)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	result := []record{}
	for _, vid := range ids {
		r, err := s.version(ctx, id, vid)
		if err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, nil
}

func (s *Store) Versions(ctx context.Context, id string, required []string) ([]Version, error) {
	c, err := s.resource(ctx, id)
	if err != nil {
		return nil, err
	}
	records, err := s.records(ctx, id)
	if err != nil {
		return nil, err
	}
	versions := []Version{}
	recent := 0
	for _, r := range records {
		if r.ID == c.current {
			r.ProtectedReasons = append(r.ProtectedReasons, "current")
		}
		if r.ID == c.pending {
			r.ProtectedReasons = append(r.ProtectedReasons, "pending")
		} else {
			if recent < 3 {
				r.ProtectedReasons = append(r.ProtectedReasons, "recent")
			}
			recent++
		}
		var active bool
		if err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM certificate_runs WHERE certificate_id=? AND status IN ('pending','running','needs_review') AND ? IN (before_version_id,after_version_id))
 OR EXISTS(SELECT 1 FROM certificate_file_operations WHERE certificate_id=? AND stage<>'done' AND ? IN (before_version_id,after_version_id))
 OR EXISTS(SELECT 1 FROM certificate_sync_tasks WHERE certificate_id=? AND active=1 AND ? IN (version_id,before_version_id))
 OR EXISTS(SELECT 1 FROM certificate_sync_pending WHERE certificate_id=? AND version_id=?)`, id, r.ID, id, r.ID, id, r.ID, id, r.ID).Scan(&active); err != nil {
			return nil, err
		}
		if active {
			r.ProtectedReasons = append(r.ProtectedReasons, "in_use")
		}
		if r.ID != c.current && r.ID != c.pending {
			_, e := s.restorable(id, r, required)
			r.CanRestore = e == nil
		}
		versions = append(versions, r.Version)
	}
	return versions, nil
}

func (s *Store) timestamp() string { return s.Now().UTC().Format(time.RFC3339Nano) }
