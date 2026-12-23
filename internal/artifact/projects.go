package artifact

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/clock"
)

// Projects owns the manager's editable templates, immutable snapshots and
// operation records. The storage lock also covers a separately mounted root.
type Projects struct {
	staging       bool
	boundary      func(context.Context, string) (int64, string)
	restoreCheck  func(context.Context, string, string) bool
	relations     *relationBook
	closeOnce     sync.Once
	closeErr      error
	db            *sql.DB
	root, private string
	max           int64
	mount         uint64
	key           [32]byte
	lock          *flock.Flock
	directoryMu   sync.RWMutex
	mu            sync.Mutex
	busy          map[string]bool
	blocked       map[string]string
	ctx               context.Context
	cancel            context.CancelFunc
	wg                sync.WaitGroup
	manifestReads     atomic.Int64
	treeWalks         atomic.Int64
	snapshotBodyReads atomic.Int64
}

// ReadStats reports cumulative template read counts for observability and testing.
type ReadStats struct {
	ManifestReads     int64
	TreeWalks         int64
	SnapshotBodyReads int64
}

func (p *Projects) ReadStats() ReadStats {
	return ReadStats{
		ManifestReads:     p.manifestReads.Load(),
		TreeWalks:         p.treeWalks.Load(),
		SnapshotBodyReads: p.snapshotBodyReads.Load(),
	}
}

type Project struct {
	indexed  bool
	ID       string `json:"template_id,omitempty"`
	Name     string `json:"template_name"`
	Latest   *int64 `json:"latest_version"`
	Auto     bool   `json:"auto_scan"`
	Locked   bool   `json:"locked"`
	Missing  bool   `json:"directory_missing"`
	Updates  bool   `json:"has_updates"`
	Verified bool   `json:"deployment_relations_verified"`
	Problem  string `json:"problem,omitempty"`
}

func NewProjects(db *sql.DB, root string, max int64) *Projects {
	p := &Projects{db: db, root: root, max: max, busy: map[string]bool{}, blocked: map[string]string{}}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	rand.Read(p.key[:])
	return p
}

func (p *Projects) Start(ctx context.Context) error {
	if err := os.MkdirAll(p.root, 0700); err != nil {
		return err
	}
	st, err := os.Lstat(p.root)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("invalid artifact_dir")
	}
	_, mount, err := fileIdentity(p.root)
	if err != nil {
		return err
	}
	p.mount = mount
	p.private = filepath.Join(filepath.Dir(p.root), "."+filepath.Base(p.root)+".stackpier")
	if _, parent, err := fileIdentity(filepath.Dir(p.root)); err != nil {
		return err
	} else if parent != mount {
		// A mount root has no same-mount sibling. Reuse an already excluded
		// template name at storage level, outside all project directories.
		p.private = filepath.Join(p.root, lockFile)
	}
	if err = os.MkdirAll(p.private, 0700); err != nil {
		return err
	}
	if _, _, err = checkNode(p.private, true, mount); err != nil {
		return err
	}
	p.lock = flock.New(filepath.Join(p.private, "storage.lock"))
	ok, err := p.lock.TryLock()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("template storage in use")
	}
	if err = p.restoreRenames(); err != nil {
		return err
	}
	if err = p.restoreDeletes(); err != nil {
		return err
	}
	if err = p.restoreUploads(); err != nil {
		return err
	}
	if err = p.restoreSnapshots(); err != nil {
		return err
	}
	if err = p.reconcileNames(ctx); err != nil {
		return err
	}
	if err = p.interruptOperations(ctx); err != nil {
		return err
	}
	return p.indexStorage(ctx)
}

// During installer health checks the old supervisor can still restore a
// name-based database. It deliberately never restores the template store.
func (p *Projects) DeferMigration() { p.staging = true }

func (p *Projects) CompleteMigration(ctx context.Context) error {
	if !p.staging {
		return nil
	}
	p.staging = false
	return p.indexStorage(ctx)
}

func (p *Projects) indexStorage(ctx context.Context) error {
	names, err := p.names(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		if p.blocked[gateName(name)] != "" {
			continue
		}
		if err := p.recoverIndex(ctx, name); err != nil {
			if p.staging {
				return fmt.Errorf("模板 %q 无法迁移: %w", name, err)
			}
			if _, e := p.db.ExecContext(ctx, `INSERT INTO project_templates(template_name,template_id,problem,deployment_relations_verified,legacy_directory)
 VALUES(?,?,'history_conflict',0,1) ON CONFLICT(template_name) DO UPDATE SET problem=excluded.problem`, name, uuid.NewString()); e != nil {
				return e
			}
		}
	}
	if p.staging {
		return nil
	}
	if err := p.openRelations(ctx); err != nil {
		return err
	}
	p.wg.Go(p.daily)
	return nil
}
func (p *Projects) Close() { _ = p.Shutdown() }
func (p *Projects) Shutdown() error {
	p.closeOnce.Do(func() {
		p.cancel()
		p.wg.Wait()
		if p.relations != nil {
			p.closeErr = p.checkpointRelations()
		}
		if p.lock != nil {
			p.closeErr = errors.Join(p.closeErr, p.lock.Unlock())
		}
	})
	return p.closeErr
}
func (p *Projects) MaxBytes() int64 { return p.max }

func gateName(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(name)
	}
	return name
}
func (p *Projects) acquire(name string) (func(), error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	// A first import starts with just a directory name. Hold both keys
	// once indexed, so UUID clients cannot enter while that import finishes.
	id, label := name, name
	err := p.db.QueryRow("SELECT template_id,template_name FROM project_templates WHERE "+selector(name), name).Scan(&id, &label)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	id, label = gateName(id), gateName(label)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.blocked[id] != "" || p.blocked[label] != "" {
		return nil, conflict("recovery_required")
	}
	if p.busy[id] || p.busy[label] {
		return nil, conflict("template_busy")
	}
	p.busy[id], p.busy[label] = true, true
	return func() {
		p.mu.Lock()
		delete(p.busy, id)
		delete(p.busy, label)
		p.mu.Unlock()
	}, nil
}
func (p *Projects) block(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked[gateName(name)] = name
}

func (p *Projects) names(ctx context.Context) ([]string, error) {
	entries, err := os.ReadDir(p.root)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() && validateName(entry.Name()) == nil {
			if !isID(entry.Name()) {
				set[entry.Name()] = true
			}
		}
	}
	rows, err := p.db.QueryContext(ctx, "SELECT template_name FROM project_templates")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			return nil, err
		}
		if err = validateName(name); err != nil {
			return nil, err
		}
		set[name] = true
	}
	p.mu.Lock()
	for _, name := range p.blocked {
		set[name] = true
	}
	p.mu.Unlock()
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, rows.Err()
}

func (p *Projects) project(ctx context.Context, name string) (Project, bool, error) {
	item := Project{Name: name, Verified: true}
	if err := validateName(name); err != nil {
		return item, false, err
	}
	err := p.db.QueryRowContext(ctx, "SELECT template_id,template_name,latest_version,has_updates,deployment_relations_verified,problem FROM project_templates WHERE "+selector(name), name).Scan(&item.ID, &item.Name, &item.Latest, &item.Updates, &item.Verified, &item.Problem)
	known := err == nil
	item.indexed = known
	if !known && !errors.Is(err, sql.ErrNoRows) {
		return item, false, err
	}
	if isID(name) && !known {
		item.Missing = true
		return item, false, nil
	}
	dir := p.dir(name)
	_, _, err = checkNode(dir, true, p.mount)
	if os.IsNotExist(err) {
		item.Missing = true
		return item, known, nil
	}
	if err != nil {
		return item, known, err
	}
	if runtime.GOOS == "windows" {
		entries, err := os.ReadDir(p.root)
		if err != nil {
			return item, known, err
		}
		if !slices.ContainsFunc(entries, func(d os.DirEntry) bool { return d.Name() == filepath.Base(dir) }) {
			return item, known, conflict("name_mismatch")
		}
	}
	for marker, dst := range map[string]*bool{scanFile: &item.Auto, lockFile: &item.Locked} {
		_, _, err := checkNode(filepath.Join(dir, marker), false, p.mount)
		if err != nil && !os.IsNotExist(err) {
			return item, known, err
		}
		*dst = err == nil
	}
	return item, known, nil
}
func (p *Projects) List(ctx context.Context) ([]Project, error) {
	// A directory and its index must appear under the same name in a list.
	p.directoryMu.RLock()
	defer p.directoryMu.RUnlock()
	names, err := p.names(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]Project, 0, len(names))
	for _, name := range names {
		item, _, e := p.project(ctx, name)
		if e != nil {
			item.Problem = "unsafe_directory"
		}
		p.mu.Lock()
		if p.blocked[gateName(name)] != "" || p.blocked[gateName(item.ID)] != "" {
			item.Problem = "recovery_required"
		}
		p.mu.Unlock()
		items = append(items, item)
	}
	return items, nil
}
func (p *Projects) SetAuto(ctx context.Context, name string, on bool) (Project, error) {
	unlock, err := p.acquire(name)
	if err != nil {
		return Project{}, err
	}
	defer unlock()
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
	if item.Auto != on {
		path := filepath.Join(p.dir(name), scanFile)
		if on {
			err = createMarker(path)
		} else {
			err = os.Remove(path)
			if err == nil {
				err = syncDirectory(p.dir(name))
			}
		}
		if err != nil {
			return item, err
		}
	}
	item, _, err = p.project(ctx, name)
	return item, err
}
func createMarker(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close(), syncDirectory(filepath.Dir(path)))
}

func (p *Projects) daily() {
	for {
		now := clock.Now()
		next := time.Date(now.Year(), now.Month(), now.Day(), 5, 0, 0, 0, clock.Location())
		if !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-p.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			p.checkUpdates(p.ctx)
		}
	}
}
func (p *Projects) checkUpdates(ctx context.Context) {
	names, err := p.names(ctx)
	if err != nil {
		return
	}
	for _, name := range names {
		unlock, e := p.acquire(name)
		if e != nil {
			continue
		}
		func() {
			defer unlock()
			item, _, e := p.project(ctx, name)
			if e != nil || !item.Auto || item.Locked {
				return
			}
			state, e := p.inspect(ctx, name)
			if e != nil || state.Work.Locked {
				return
			}
			if e = p.index(ctx, name, state.History, nil); e != nil {
				return
			}
			_, _ = p.db.ExecContext(ctx, "UPDATE project_templates SET has_updates=? WHERE template_name=?", state.changed(), name)
		}()
	}
}
