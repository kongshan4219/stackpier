package backup

import (
	"archive/tar"
	"bytes"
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
	return importFixtureWithDefinition(t, l, sampleDefinition)
}

func importFixtureWithDefinition(t *testing.T, l *Library, definition string) ImportInput {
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
	for file, text := range map[string]string{"stackpier-backup.json": definition, "dump.sh": "true", "lib.sh": "true"} {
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
			in := ImportInput{TemplateID: list[0].ID, Version: *list[0].Latest, FormatID: "mysql-full-sql", FormatVersion: 1, Entries: sampleData("SELECT 'SECRET';")}
			if _, e = l.db.Exec("INSERT INTO backup_template_settings VALUES(?,1,?,?,'now')", in.TemplateID, in.Version, libraryDigest([]byte(definition))); e != nil {
				t.Fatal(e)
			}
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
	decl := strings.NewReplacer("mysql-full-sql", "workspace", `"path":"all_databases.sql","type":"file"`, `"path":"tree","type":"directory"`).Replace(sampleDefinition)
	in := importFixtureWithDefinition(t, l, decl)
	in.FormatID = "workspace"
	in.Entries = []Entry{{Path: "tree", Type: "directory"}, {Path: "tree/empty", Type: "directory"}, {Path: "tree/a", Type: "file", Size: 2}, {Path: "tree/b", Type: "file", Size: 2}}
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
	if err = l.Download(ctx, result.ResultID, DownloadInput{Token: preview["confirm_token"].(string)}, func(string, int64) io.Writer { return &out }); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	expected := map[string]string{"tree": "", "tree/empty": "", "tree/a": "aa", "tree/b": "bb"}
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
