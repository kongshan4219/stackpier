//go:build linux

package backup

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

// Run only on an authorized disposable guest:
// unshare --mount --propagation private -- env STACKPIER_TEST_PRIVATE_MOUNTS=1 ./backup.test -test.v -test.run '^TestLinuxLibraryMounts$'
func TestLinuxLibraryMounts(t *testing.T) {
	if os.Getenv("STACKPIER_TEST_PRIVATE_MOUNTS") != "1" {
		t.Skip("requires an explicitly isolated private mount namespace")
	}
	current, err := os.Stat("/proc/self/ns/mnt")
	host, e := os.Stat("/proc/1/ns/mnt")
	if err != nil || e != nil || os.SameFile(current, host) {
		t.Fatal("refusing to mount in host namespace")
	}
	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil || strings.Contains(string(info), " shared:") || strings.Contains(string(info), " master:") {
		t.Fatal("mount propagation is not private")
	}
	db, cfg := libraryFixture(t)
	cfg.BackupLimits.MinFreeBytes = 1 << 20
	d := &cfg.BackupDestinations[0]
	d.Kind, d.MountPoint, d.ExpectedDevice = "mount", d.Path, "spm7-test-replica"
	mount := func(dir, device string) {
		t.Helper()
		if err := unix.Mount(device, dir, "tmpfs", unix.MS_NODEV|unix.MS_NOEXEC|unix.MS_NOSUID, "size=16m,mode=0700"); err != nil {
			t.Fatal(err)
		}
	}
	mount(cfg.WorkloadBackupDir, "spm7-test-primary")
	mount(d.Path, d.ExpectedDevice)
	t.Cleanup(func() {
		for _, root := range []string{d.Path, cfg.WorkloadBackupDir} {
			if err := unix.Unmount(root, unix.MNT_DETACH); err != nil && err != unix.EINVAL {
				t.Error(err)
			}
		}
	})
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = l.CheckDestination("disk", 4096); err != nil {
		t.Fatal(err)
	}
	plan, work := uuid.NewString(), uuid.NewString()
	source := sampleSource(plan, uuid.NewString(), work)
	old, err := sampleSave(ctx, l, source, "baseline")
	if err != nil {
		t.Fatal(err)
	}
	rule := Rule{ID: uuid.NewString(), Compression: "gzip", MemberIDs: []string{"a"}, DestinationIDs: []string{"disk"}}
	archive, err := l.Archive(ctx, plan, source.BatchID, rule, map[string]string{"a": old.ID})
	if err != nil {
		t.Fatal(err)
	}
	mount(d.Path, "spm7-test-replacement")
	if _, err = l.Copy(ctx, archive.ID, d.ID); libraryReason(err) != "mount_changed" {
		t.Fatal("did not detect mount exchange", err)
	}
	if content, err := os.ReadDir(d.Path); err != nil || len(content) > 0 {
		t.Fatal("wrote to replacement device")
	}
	if err = unix.Unmount(d.Path, 0); err != nil {
		t.Fatal(err)
	}
	copy, err := l.Copy(ctx, archive.ID, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	rd, err := l.openReader(ctx, old.ID, copy.ID, "read")
	if err != nil {
		t.Fatal(err)
	}
	if err = rd.Close(); err != nil {
		t.Fatal(err)
	}
	t.Log("wrong mount refused without writing, original mount restored, copy and member extraction verified")
	// Fill this private tmpfs after the initial reservation, while receiving.
	filler := filepath.Join(cfg.WorkloadBackupDir, ".staging", "pressure")
	filled := false
	_, err = l.Save(ctx, sampleSource(plan, uuid.NewString(), work), sampleData("next"), nil, func(_ string, _ int, w io.Writer) error {
		f, e := os.OpenFile(filler, os.O_EXCL|os.O_CREATE|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		defer f.Close()
		block := make([]byte, 64<<10)
		for range 300 {
			if _, e = f.Write(block); e != nil {
				filled = errors.Is(e, unix.ENOSPC)
				break
			}
		}
		_, e = io.WriteString(w, "next")
		return e
	})
	if !filled || libraryReason(err) != "insufficient_space" {
		t.Fatal("failed to stop mid-transfer at ENOSPC", filled, err)
	}
	if err = os.Remove(filler); err != nil {
		t.Fatal(err)
	}
	readSample(t, l, old.ID, "baseline")
	t.Log("real tmpfs ENOSPC after reservation stopped new transfer, baseline still readable")
	next := sampleSource(plan, uuid.NewString(), work)
	stamp := time.Now().UTC().Add(time.Second)
	next.DataAt = &stamp
	latest, err := sampleSave(ctx, l, next, "new")
	if err != nil {
		t.Fatal(err)
	}
	// A mount point cannot be renamed. Force a real failure between the
	// durable deletion intent and the move into the private trash directory.
	obj := old.Objects[0]
	dir := filepath.Join(cfg.WorkloadBackupDir, obj.Path)
	if err = unix.Mount(dir, dir, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	if err = l.deleteObject(ctx, obj); !errors.Is(err, unix.EBUSY) {
		t.Fatal("expected busy mount during isolation", err)
	}
	if err = unix.Unmount(dir, 0); err != nil {
		t.Fatal(err)
	}
	if l.Ready() == nil {
		t.Fatal("did not freeze a pending deletion")
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err = os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("pending removal was not reconciled", err)
	}
	readSample(t, l, old.ID, "baseline")
	readSample(t, l, latest.ID, "new")
	t.Log("EBUSY stopped reclamation, restart reconciled the recorded object only")
	// A mount below a staged directory must not be traversed by recursive
	// removal. Both sides of the test are disposable private tmpfs trees.
	session := uuid.NewString()
	staged := filepath.Join(cfg.WorkloadBackupDir, ".staging", session)
	attached := filepath.Join(staged, "payload")
	outside := filepath.Join(cfg.WorkloadBackupDir, ".staging", "other")
	for _, dir := range []string{attached, outside} {
		if err = os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	witness := filepath.Join(outside, "preserve")
	if err = os.WriteFile(witness, []byte("separate"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = unix.Mount(outside, attached, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO backup_operations(id,kind,status,created_at,updated_at,expires_at)
	 VALUES(?,'import','uploading','now','now',?)`, session, importExpiry()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO backup_import_entries(operation_id,entry_index,relative_path,entry_type,size_bytes)
	 VALUES(?,0,'preserve','file',7)`, session); err != nil {
		t.Fatal(err)
	}
	_, uploadErr := l.Upload(ctx, session, 0, strings.NewReader("updated"))
	removeErr := removePrivate(cfg.WorkloadBackupDir, ".staging/"+session)
	if err = unix.Unmount(attached, 0); err != nil {
		t.Fatal(err)
	}
	if value, e := os.ReadFile(witness); uploadErr == nil || removeErr == nil || e != nil || string(value) != "separate" {
		t.Fatal("upload or removal crossed nested bind mount")
	}
	t.Log("nested bind mount blocked before upload replacement and recursive cleanup")
	if err = unix.Unmount(d.Path, unix.MNT_DETACH); err != nil {
		t.Fatal(err)
	}
	if err = l.CheckDestination(d.ID, 0); err == nil {
		t.Fatal("accepted unmounted destination")
	}
	if _, err = l.Copy(ctx, archive.ID, d.ID); err == nil {
		t.Fatal("copied to bare mount point")
	}
	if list, err := os.ReadDir(d.Path); err != nil || len(list) != 0 {
		t.Fatal("created files on bare mount point", err)
	}
	readSample(t, l, old.ID, "baseline")
	t.Log("detached replica refused, underlying directory untouched and main archive still readable")
}
