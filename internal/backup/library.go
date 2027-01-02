package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/config"
)

const (
	IndependentDestinationID = "__independent__"
	ArchiveLayoutRecoveryV4  = "recovery_point_v4"
	archiveFormatVersionV4   = 4
)

type Library struct {
	db            *sql.DB
	cfg           config.Config
	templates     *artifact.Projects
	configUpdater func(context.Context, func(*config.EditableSettings) error) error
	primary       *libraryRoot
	independent   *libraryRoot
	roots         map[string]*libraryRoot
	serial        sync.Mutex // durable journal order and destructive admission
	sequence      int64
	head          string
	review        atomic.Bool
	migrating     atomic.Bool
	staleReads    bool // guarded by serial until the first complete replay
	space         sync.Mutex
	reserved      map[string]int64
	fetching      chan struct{}
	uploads       sync.Map
	ctx           context.Context
	cancel        context.CancelFunc
	stop          sync.Mutex
	jobs          sync.WaitGroup
	closed        atomic.Bool
}

type rootIdentity struct {
	ID            string `json:"id"`
	Role          string `json:"role"`
	DestinationID string `json:"destination_id"`
	FormatVersion int    `json:"format_version"`
	Device        string `json:"device"`
	MountPoint    string `json:"mount_point"`
	Identity      string `json:"identity"`
}

type libraryRoot struct {
	rootIdentity
	path    string
	minFree int64
	lock    *flock.Flock
	digest  string
	err     error
	writing chan struct{}
}

func (l *Library) DB() *sql.DB { return l.db }
func (l *Library) SetConfigUpdater(fn func(context.Context, func(*config.EditableSettings) error) error) {
	l.configUpdater = fn
}
func (l *Library) SetTemplates(templates *artifact.Projects) { l.templates = templates }
func (l *Library) StoreID() string {
	if l == nil || l.primary == nil || l.primary.err != nil || l.closed.Load() {
		return ""
	}
	return l.primary.ID
}

func (l *Library) DualDisk() bool {
	return l != nil && l.cfg.BackupIndependentDir != ""
}

// storageMode is the configured storage policy, independent of disk readiness.
func (l *Library) storageMode() string {
	if l.DualDisk() {
		return "dual"
	}
	return "single"
}

func (l *Library) IndependentReady() error {
	if !l.DualDisk() {
		return nil
	}
	if l.migrating.Load() {
		return conflictLibrary("storage_migration_in_progress")
	}
	if l.independent == nil || l.independent.err != nil {
		if l.independent != nil && l.independent.err != nil {
			return l.independent.err
		}
		return unavailableLibrary("independent_store_unavailable")
	}
	_, err := l.independent.check()
	return err
}

func (l *Library) Ready() error {
	if l.StoreID() == "" {
		return unavailableLibrary("store_unavailable")
	}
	if l.migrating.Load() {
		return conflictLibrary("storage_migration_in_progress")
	}
	if l.review.Load() {
		return unavailableLibrary("reconciliation_required")
	}
	_, err := l.primary.check()
	return err
}

// A restricted library is retained for diagnostics. Its absence must not stop
// unrelated services or cause an empty store to be initialized on another disk.
func OpenLibrary(ctx context.Context, db *sql.DB, cfg config.Config) (*Library, error) {
	if cfg.BackupLimits.MaxEntries == 0 {
		cfg.BackupLimits = config.DefaultBackupLimits()
	}
	l := &Library{cfg: cfg, db: db, roots: map[string]*libraryRoot{}, reserved: map[string]int64{}, fetching: make(chan struct{}, cfg.BackupLimits.FetchConcurrency)}
	l.ctx, l.cancel = context.WithCancel(context.Background())
	l.primary = l.bind(ctx, config.BackupDestination{Kind: "primary", Path: cfg.WorkloadBackupDir, MinFreeBytes: cfg.BackupLimits.MinFreeBytes})
	if l.primary.err != nil {
		return l, l.primary.err
	}
	if cfg.BackupIndependentDir != "" {
		minFree := cfg.BackupIndependentMinFreeBytes
		if minFree <= 0 {
			minFree = cfg.BackupLimits.MinFreeBytes
		}
		l.independent = l.bind(ctx, config.BackupDestination{
			ID:             IndependentDestinationID,
			Kind:           "independent",
			Path:           cfg.BackupIndependentDir,
			MountPoint:     cfg.BackupIndependentMountPoint,
			ExpectedDevice: cfg.BackupIndependentExpectedDevice,
			MinFreeBytes:   minFree,
		})
	}
	for _, d := range cfg.BackupDestinations {
		l.bind(ctx, d)
	}
	recoveryErr := l.recoverLibrary(ctx)
	if recoveryErr != nil {
		l.review.Store(true)
	}
	l.expireImports(ctx)
	l.jobs.Go(func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-l.ctx.Done():
				return
			case <-ticker.C:
				l.expireImports(l.ctx)
			}
		}
	})
	return l, recoveryErr
}

func (l *Library) Close() error {
	l.stop.Lock()
	defer l.stop.Unlock()
	if l.closed.Swap(true) {
		return nil
	}
	l.cancel()
	l.jobs.Wait()
	var err error
	for _, root := range l.roots {
		if root.lock != nil {
			err = errors.Join(err, root.lock.Close())
		}
	}
	return err
}

func (l *Library) bind(ctx context.Context, d config.BackupDestination) *libraryRoot {
	r := &libraryRoot{path: filepath.Clean(d.Path), minFree: d.MinFreeBytes, writing: make(chan struct{}, l.cfg.BackupLimits.DestinationConcurrency)}
	r.DestinationID = d.ID
	r.Role = d.Kind
	l.roots[d.ID] = r
	r.err = l.bindRoot(ctx, r, d)
	return r
}

func (l *Library) bindRoot(ctx context.Context, r *libraryRoot, d config.BackupDestination) error {
	unavailable := unavailableLibrary("store_unavailable")
	changed := unavailableLibrary("mount_changed")
	if !filepath.IsAbs(r.path) {
		return unavailable
	}
	if _, err := privatePath(r.path, "."); err != nil {
		return unavailable
	}
	v, err := inspectVolume(r.path)
	if err != nil {
		return unavailable
	}
	if (d.Kind == "mount" || d.MountPoint != "" || d.ExpectedDevice != "") && (v.Mount != filepath.Clean(d.MountPoint) || v.Device != d.ExpectedDevice) {
		return changed
	}
	var id, dir, device, mount string
	var format int
	err = l.db.QueryRowContext(ctx, "SELECT id,root,device,mount_point,format_version FROM backup_stores WHERE destination_id=?", d.ID).Scan(&id, &dir, &device, &mount, &format)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	st, stErr := ReadSystemStatus(ctx, l.db)
	frozen := stErr == nil && st.Mode == BackupModeFrozenLegacy
	compatibleFormat := format == backupFormatVersionV2 || format == archiveFormatVersionV4 || (frozen && format == backupFormatVersionV1)
	if id != "" && (dir != r.path || device != v.Device || mount != v.Mount || !compatibleFormat) {
		if id != "" && !frozen && format == backupFormatVersionV1 && dir == r.path && device == v.Device && mount == v.Mount {
			if _, uerr := l.db.ExecContext(ctx, `UPDATE backup_system_state SET mode=?, legacy_detected_at=? WHERE id=1`, BackupModeFrozenLegacy, libraryNow()); uerr == nil {
				frozen = true
			}
		} else {
			return changed
		}
	}
	if d.ID == "" {
		marker, e := l.cfg.BackupStoreID()
		if e != nil || marker != "" && id != "" && marker != id {
			return changed
		}
		if marker != "" {
			id = marker
		}
	}
	lockPath := filepath.Join(r.path, ".lock")
	if st, e := os.Lstat(lockPath); e == nil && !st.Mode().IsRegular() {
		return unavailable
	}
	lock := flock.New(lockPath, flock.SetPermissions(0600))
	if ok, e := lock.TryLock(); !ok || e != nil {
		return unavailable
	}
	r.lock = lock
	targetFormat := backupFormatVersionV2
	if frozen && format == backupFormatVersionV1 {
		targetFormat = backupFormatVersionV1
	}
	r.FormatVersion, r.MountPoint, r.Device, r.Identity = targetFormat, v.Mount, v.Device, v.Identity
	raw, err := readPrivate(r.path, "store.json", 4096)
	if os.IsNotExist(err) && id == "" {
		entries, e := os.ReadDir(r.path)
		if e != nil || len(entries) != 1 || entries[0].Name() != ".lock" {
			return changed
		}
		r.ID = uuid.NewString()
		raw, err = json.Marshal(r.rootIdentity)
		if err == nil {
			err = writePrivate(r.path, "store.json", raw)
		}
	}
	if err != nil {
		return changed
	}
	var m rootIdentity
	if json.Unmarshal(raw, &m) != nil || !libraryUUID(m.ID) || id != "" && id != m.ID {
		return changed
	}
	if m.FormatVersion == backupFormatVersionV1 && r.FormatVersion == backupFormatVersionV2 {
		// Upgrade an empty v1 store cleanly; otherwise enter frozen_legacy to
		// protect existing archives from silent reuse or deletion.
		jDir := filepath.Join(r.path, "journal")
		jEntries, jErr := os.ReadDir(jDir)
		if jErr == nil && len(jEntries) == 0 && d.ID == "" && id == "" {
			m.FormatVersion = backupFormatVersionV2
			raw, err = json.Marshal(m)
			if err != nil || replacePrivate(r.path, "store.json", raw) != nil {
				return changed
			}
		} else {
			if _, uerr := l.db.ExecContext(ctx, `UPDATE backup_system_state SET mode=?, legacy_detected_at=? WHERE id=1`, BackupModeFrozenLegacy, libraryNow()); uerr == nil {
				r.FormatVersion = backupFormatVersionV1
			}
		}
	}
	r.ID = m.ID
	if r.rootIdentity != m {
		return changed
	}
	r.digest = libraryDigest(raw)
	if _, err = makePrivateDir(r.path, ".staging"); err != nil {
		return unavailable
	}
	if d.ID == "" {
		if _, err = makePrivateDir(r.path, "journal"); err != nil {
			return unavailable
		}
	}
	_, err = l.db.ExecContext(ctx, `INSERT INTO backup_stores(id,role,destination_id,root,device,mount_point,format_version) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(id) DO NOTHING`, r.ID, d.Kind, d.ID, r.path, r.Device, r.MountPoint, r.FormatVersion)
	return err
}

func libraryUUID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil && id == u.String()
}

func (r *libraryRoot) check() (volumeInfo, error) {
	if r == nil {
		return volumeInfo{}, unavailableLibrary("store_unavailable")
	}
	if r.err != nil {
		return volumeInfo{}, r.err
	}
	v, err := inspectVolume(r.path)
	if err != nil {
		return v, unavailableLibrary("store_unavailable")
	}
	if v.Identity != r.Identity || v.Mount != r.MountPoint || v.Device != r.Device {
		return v, unavailableLibrary("mount_changed")
	}
	raw, err := readPrivate(r.path, "store.json", 4096)
	if err != nil || libraryDigest(raw) != r.digest {
		return v, unavailableLibrary("mount_changed")
	}
	return v, nil
}

func (l *Library) CheckDestination(id string, bytes int64) error {
	if err := l.Ready(); err != nil {
		return err
	}
	_, err := l.reserve(l.roots[id], bytes, true)
	return err
}

type reservation struct {
	l       *Library
	root    *libraryRoot
	device  string
	left    int64
	checked int64
}

func (l *Library) reserve(root *libraryRoot, bytes int64, preview bool) (*reservation, error) {
	l.space.Lock()
	defer l.space.Unlock()
	v, err := root.check()
	if err != nil {
		return nil, err
	}
	if bytes < 0 || bytes > v.Free-root.minFree-l.reserved[v.Filesystem] {
		return nil, unavailableLibrary("insufficient_space")
	}
	if !preview {
		l.reserved[v.Filesystem] += bytes
	}
	return &reservation{l: l, root: root, device: v.Filesystem, left: bytes}, nil
}

func (r *reservation) release() {
	r.l.space.Lock()
	defer r.l.space.Unlock()
	r.l.reserved[r.device] -= r.left
	r.left = 0
}

func (r *reservation) take(n int64) error {
	if n < 0 || n > r.left {
		return unavailableLibrary("insufficient_space")
	}
	if r.checked < n {
		v, err := r.root.check()
		if err != nil {
			return err
		}
		if n > v.Free-r.root.minFree {
			return unavailableLibrary("insufficient_space")
		}
		r.checked = min(4<<20, v.Free-r.root.minFree)
	}
	r.l.space.Lock()
	r.left -= n
	r.l.reserved[r.device] -= n
	r.l.space.Unlock()
	r.checked -= n
	return nil
}

func libraryNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }
