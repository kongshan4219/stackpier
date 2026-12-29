package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kongshan4219/stackpier/internal/artifact"
)

func importFixture(t *testing.T, l *Library) ImportInput {
	return importFixtureWithEntries(t, l, sampleData("SELECT 'SECRET';"))
}

func importFixtureWithEntries(t *testing.T, l *Library, entries []Entry) ImportInput {
	t.Helper()
	root := filepath.Join(t.TempDir(), "projects")
	p := artifact.NewProjects(l.db, root, 1<<20)
	t.Cleanup(p.Close)
	ctx := t.Context()
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "mysql"), 0700); err != nil {
		t.Fatal(err)
	}
	for file, text := range map[string]string{"backup.sh": "#!/bin/sh\ntrue\n", "lib.sh": "true"} {
		if err := os.WriteFile(filepath.Join(root, "mysql", file), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	op, e := p.Scan(ctx, "mysql")
	if e != nil {
		t.Fatal(e)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		s, e := p.Operation(ctx, op)
		if e != nil {
			t.Fatal(e)
		}
		if s.Status == "completed" {
			list, e := p.List(ctx)
			if e != nil || len(list) != 1 || list[0].Latest == nil {
				t.Fatalf("%+v %+v %v", s, list, e)
			}
			in := ImportInput{TemplateID: list[0].ID, Version: *list[0].Latest, Entries: entries}
			l.SetTemplates(p)
			return in
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("scan interrupted")
	return ImportInput{}
}

func TestImportIsResumableAndVerified(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	in := importFixture(t, l)
	preview, err := l.PreviewImport(ctx, in)
	if err != nil || preview["confirm_token"] == nil {
		t.Fatalf("preview %v %v", preview, err)
	}
	if id, _ := cfg.BackupStoreID(); id != "" {
		t.Fatal("preview marked store")
	}
	in.ConfirmToken = preview["confirm_token"].(string)
	s, err := l.CreateImport(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, e := l.Upload(ctx, s.ID, 0, strings.NewReader("short")); e == nil {
		t.Fatal("short upload")
	}
	if e := l.CommitImport(ctx, s.ID); e == nil {
		t.Fatal("committed partial upload")
	}
	for i := 0; i < 2; i++ {
		if _, e := l.Upload(ctx, s.ID, 0, strings.NewReader("SELECT 'SECRET';")); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := l.Upload(ctx, s.ID, 0, strings.NewReader("SELECT 'FAKED!';")); e == nil {
		t.Fatal("mutated entry")
	}
	if err = l.CommitImport(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	op := waitLibrary(t, l, s.ID)
	if op.Status != "succeeded" {
		t.Fatal(op)
	}
	r, err := l.Record(ctx, op.ResultID)
	if err != nil || r.SourceKind != "import" || r.WorkloadID != "" || r.DataAt != nil || r.SourceVerified {
		t.Fatalf("%+v %v", r, err)
	}
	readSample(t, l, r.ID, "SELECT 'SECRET';")
}

func TestImportDirectoryResumeAfterCrash(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	in := importFixtureWithEntries(t, l, []Entry{{Path: "tree", Type: "directory"}, {Path: "tree/empty", Type: "directory"}, {Path: "tree/a", Type: "file", Size: 2}, {Path: "tree/b", Type: "file", Size: 2}})
	preview, err := l.PreviewImport(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	in.ConfirmToken = preview["confirm_token"].(string)
	s, err := l.CreateImport(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.Upload(ctx, s.ID, 2, strings.NewReader("aa")); err != nil {
		t.Fatal(err)
	}
	if _, err = l.Upload(ctx, s.ID, 3, strings.NewReader("bbb")); err == nil {
		t.Fatal("overlong file")
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	// A power loss can leave the private writer's temporary file on disk.
	partial := filepath.Join(cfg.WorkloadBackupDir, ".staging", s.ID, ".writing-"+uuid.NewString())
	if err = os.WriteFile(partial, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	l, err = OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s, err = l.Import(ctx, s.ID)
	if err != nil || !s.Entries[2].Received || s.Entries[3].Received {
		t.Fatal(s, err)
	}
	if _, err = l.Upload(ctx, s.ID, 3, strings.NewReader("bb")); err != nil {
		t.Fatal(err)
	}
	if err = l.CommitImport(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	result := waitLibrary(t, l, s.ID)
	if result.Status != "succeeded" {
		t.Fatalf("failed to resume private staging after a crash: %+v", result)
	}
	preview, err = l.PreviewDownload(ctx, result.ResultID, DownloadInput{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	var gotTarget DownloadTarget
	if err = l.Download(ctx, result.ResultID, DownloadInput{Token: preview["confirm_token"].(string)}, func(target DownloadTarget) io.Writer {
		gotTarget = target
		return &out
	}); err != nil {
		t.Fatal(err)
	}
	if gotTarget.Format != DownloadFormatTarGz || gotTarget.Filename != result.ResultID+".tar.gz" || gotTarget.SizeBytes != -1 {
		t.Fatalf("unexpected download target: %+v", gotTarget)
	}
	gz, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	expected := map[string]string{"tree/": "", "tree/empty/": "", "tree/a": "aa", "tree/b": "bb"}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		content, ok := expected[h.Name]
		actual, e := io.ReadAll(tr)
		if e != nil || !ok || string(actual) != content {
			t.Fatal(h.Name, string(actual), e)
		}
		delete(expected, h.Name)
	}
	if len(expected) != 0 {
		t.Fatal("missing entries", expected)
	}
}

func TestImportDeclaredManifestRejectsMixedSource(t *testing.T) {
	db, cfg := libraryFixture(t)
	ctx := t.Context()
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	a, b := libraryDigest([]byte("aa")), libraryDigest([]byte("bb"))
	in := importFixtureWithEntries(t, l, []Entry{
		{Path: "empty", Type: "directory"},
		{Path: "a.txt", Type: "file", Size: 2, SHA256: a},
		{Path: "b.txt", Type: "file", Size: 2, SHA256: b},
	})
	now := time.Now().UTC()
	in.Source, in.DataAt = "snapshot A", &now
	preview, err := l.PreviewImport(ctx, in)
	if err != nil || preview["confirm_token"] == nil {
		t.Fatal(preview, err)
	}
	in.ConfirmToken = preview["confirm_token"].(string)
	s, err := l.CreateImport(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if s.TemplateID != in.TemplateID || s.Version != in.Version || s.Source != in.Source || s.DataAt == nil || !s.DataAt.Equal(now) {
		t.Fatalf("session identity: %+v", s)
	}
	if s.Entries[1].DeclaredSHA256 != a || s.Entries[2].DeclaredSHA256 != b {
		t.Fatalf("original declarations missing: %+v", s.Entries)
	}
	if _, err = l.Upload(ctx, s.ID, 1, strings.NewReader("aa")); err != nil {
		t.Fatal(err)
	}
	if _, err = l.Upload(ctx, s.ID, 1, strings.NewReader("AA")); err == nil {
		t.Fatal("accepted replacement of received file")
	}
	if _, err = l.Upload(ctx, s.ID, 2, strings.NewReader("BB")); err == nil {
		t.Fatal("accepted same-length replacement for missing file")
	}
	current, err := l.Import(ctx, s.ID)
	if err != nil || current.Entries[1].DeclaredSHA256 != a || !current.Entries[1].Received ||
		current.Entries[2].DeclaredSHA256 != b || current.Entries[2].Received {
		t.Fatalf("wrong resume state: %+v %v", current, err)
	}
	if err = l.CommitImport(ctx, s.ID); err == nil {
		t.Fatal("committed incomplete source")
	}
	if _, err = l.Upload(ctx, s.ID, 2, strings.NewReader("bb")); err != nil {
		t.Fatal(err)
	}
	if err = l.CommitImport(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	result := waitLibrary(t, l, s.ID)
	if result.Status != "succeeded" {
		t.Fatal(result)
	}
	dl, err := l.PreviewDownload(ctx, result.ResultID, DownloadInput{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = l.Download(ctx, result.ResultID, DownloadInput{Token: dl["confirm_token"].(string)}, func(DownloadTarget) io.Writer { return &out }); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	expected := map[string]string{"empty/": libraryDigest(nil), "a.txt": a, "b.txt": b}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		payload, err := io.ReadAll(tr)
		want, ok := expected[h.Name]
		if err != nil || !ok || libraryDigest(payload) != want {
			t.Fatalf("entry %s digest mismatch: %v", h.Name, err)
		}
		delete(expected, h.Name)
	}
	if len(expected) != 0 {
		t.Fatal("missing entries", expected)
	}
}
