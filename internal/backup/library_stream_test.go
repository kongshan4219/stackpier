package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

type repeatPattern struct{}

func (repeatPattern) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(i % 251)
	}
	return len(p), nil
}

func TestLibraryLargeStream(t *testing.T) {
	if os.Getenv("STACKPIER_TEST_LARGE_STREAM") != "1" {
		t.Skip("opt in to the large-file memory measurement")
	}
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	const total int64 = 128 << 20
	const limit = 32 << 20
	prior := debug.SetMemoryLimit(limit)
	defer debug.SetMemoryLimit(prior)
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	var high atomic.Uint64
	watch, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(5 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-watch.Done():
				return
			case <-t.C:
				var stat runtime.MemStats
				runtime.ReadMemStats(&stat)
				high.Store(max(high.Load(), stat.HeapAlloc))
			}
		}
	}()
	defer func() { stop(); <-done }()
	h := sha256.New()
	if _, err = io.CopyN(h, repeatPattern{}, total); err != nil {
		t.Fatal(err)
	}
	entry := Entry{Type: "file", Path: "all_databases.sql", Size: total, SHA256: hex.EncodeToString(h.Sum(nil))}
	plan, batch := uuid.NewString(), uuid.NewString()
	record, err := l.Save(ctx, sampleSource(plan, batch, uuid.NewString()), []Entry{entry}, nil, func(_ string, _ int, w io.Writer) error {
		_, e := io.CopyN(w, repeatPattern{}, total)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	rule := Rule{ID: uuid.NewString(), MemberIDs: []string{"one"}, Compression: "gzip"}
	archive, err := l.Archive(ctx, plan, batch, rule, map[string]string{"one": record.ID})
	if err != nil {
		t.Fatal(err)
	}
	replica, err := l.Copy(ctx, archive.ID, "disk")
	if err != nil {
		t.Fatal(err)
	}
	input := DownloadInput{ObjectID: replica.ID, Scope: "member"}
	view, err := l.PreviewDownload(ctx, record.ID, input)
	if err != nil {
		t.Fatal(err)
	}
	input.Token = view["confirm_token"].(string)
	h.Reset()
	if err = l.Download(ctx, record.ID, input, func(_ string, n int64) io.Writer {
		if n != total {
			t.Fatal("unexpected length")
		}
		return h
	}); err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(h.Sum(nil)) != entry.SHA256 {
		t.Fatal("stream changed")
	}
	t.Logf("source=%d bytes, sampled Go heap baseline=%d peak=%d bytes, soft memory limit=%d bytes, gzip+copy+extract+download SHA-256 matched", total, before.HeapAlloc, high.Load(), limit)
	if high.Load() == 0 || high.Load() > before.HeapAlloc+limit {
		t.Fatal("stream exceeded the heap budget")
	}
}

func TestLibraryLargeStreamManySmallFiles(t *testing.T) {
	if os.Getenv("STACKPIER_TEST_LARGE_STREAM") != "1" {
		t.Skip("opt in to the many-file publication and extraction test")
	}
	ctx := t.Context()
	db, cfg := libraryFixture(t)
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	const count = 2048
	const size = 512
	payload := func(i int) string { return strings.Repeat(fmt.Sprintf("record-%08d\n", i), size/16) }
	entries := make([]Entry, count)
	for i := range entries {
		entries[i] = Entry{Type: "file", Path: fmt.Sprintf("tree/%02d/item-%04d.dat", i/64, i), Mode: 0600, Size: size, SHA256: libraryDigest([]byte(payload(i)))}
	}
	plan, batch := uuid.NewString(), uuid.NewString()
	source := sampleSource(plan, batch, uuid.NewString())
	source.MethodID, source.FormatID = "paths", "directory"
	start := time.Now()
	record, err := l.Save(ctx, source, entries, nil, func(section string, i int, w io.Writer) error {
		if section != "payload" {
			t.Fatal("unexpected deployment data")
		}
		_, e := io.WriteString(w, payload(i))
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	if record.SizeBytes != count*size {
		t.Fatal("wrong total", record.SizeBytes)
	}
	published := time.Now()
	other, err := sampleSave(ctx, l, sampleSource(plan, batch, uuid.NewString()), "unrelated")
	if err != nil {
		t.Fatal(err)
	}
	rule := Rule{ID: uuid.NewString(), MemberIDs: []string{"tree", "other"}, Compression: "gzip", DestinationIDs: []string{"disk"}}
	pack, err := l.Archive(ctx, plan, batch, rule, map[string]string{"tree": record.ID, "other": other.ID})
	if err != nil {
		t.Fatal(err)
	}
	replica, err := l.Copy(ctx, pack.ID, "disk")
	if err != nil {
		t.Fatal(err)
	}
	archived := time.Now()
	for _, obj := range []Object{record.Objects[0], *pack, *replica} {
		if _, err = l.verifyObject(ctx, obj, record.ID, ""); err != nil {
			t.Fatalf("verify %s: %v", obj.Kind, err)
		}
	}
	verified := time.Now()
	rd, err := l.openReader(ctx, record.ID, replica.ID, "read")
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	if rd.Object.ID != replica.ID || len(rd.Entries) != count {
		t.Fatal("wrong member or replica", len(rd.Entries))
	}
	for i, e := range entries {
		if rd.Entries[i] != e {
			t.Fatalf("manifest differs at entry %d", i)
		}
		f, err := rd.OpenFile("payload", e.Path)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(io.LimitReader(f, size+1))
		closeErr := f.Close()
		if err != nil || closeErr != nil || len(raw) != size || libraryDigest(raw) != e.SHA256 {
			t.Fatalf("digest differs for %s: %v %v", e.Path, err, closeErr)
		}
	}
	if _, err = os.Stat(filepath.Join(rd.dir, "payload", "all_databases.sql")); !os.IsNotExist(err) {
		t.Fatal("extracted unrelated member", err)
	}
	if err = rd.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(rd.dir); !os.IsNotExist(err) {
		t.Fatal("leaked extraction directory", err)
	}
	t.Logf("files=%d bytes=%d gzip_bytes=%d publish=%v archive_copy=%v verify=%v extract_read=%v all SHA-256 matched; other member excluded", count, record.SizeBytes, pack.SizeBytes, published.Sub(start), archived.Sub(published), verified.Sub(archived), time.Since(verified))
}
