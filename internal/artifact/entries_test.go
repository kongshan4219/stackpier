package artifact

import (
	"bytes"
	"mime/multipart"
	"os"
	"path/filepath"
	"testing"
)

func TestEntryLifecycle(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	change := func(action, path, kind, name, token string) error {
		_, err := p.ChangeEntry(ctx, "demo", EntryChange{Action: action, Path: path, Type: kind, Name: name, Token: token})
		return err
	}
	for _, bad := range []string{"", ".", "../bad", "x/.history", "version.json", "/x", "a\\b"} {
		if change("create", bad, "directory", "", "") == nil {
			t.Fatal(bad)
		}
	}
	requireProjectOK(t, change("create", "sites", "directory", "", ""))
	requireProjectOK(t, change("create", "sites/a", "file", "", ""))
	if change("create", "app", "file", "", "") == nil {
		t.Fatal("overwrote app")
	}
	preview, err := p.ChangeEntry(ctx, "demo", EntryChange{Action: "preview", Path: "sites/a", Type: "file"})
	requireProjectOK(t, err)
	requireProjectOK(t, change("rename", "sites/a", "file", "index.html", preview.Token))
	preview, err = p.ChangeEntry(ctx, "demo", EntryChange{Action: "preview", Path: "sites", Type: "directory"})
	requireProjectOK(t, err)
	if preview.Count != 1 || change("delete", "sites", "directory", "", "") == nil {
		t.Fatal(preview)
	}
	requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("demo"), "sites", "index.html"), []byte("changed"), 0644))
	if reasonOf(change("delete", "sites", "directory", "", preview.Token)) != "preview_stale" {
		t.Fatal("stale delete")
	}
	preview, err = p.ChangeEntry(ctx, "demo", EntryChange{Action: "preview", Path: "sites", Type: "directory"})
	requireProjectOK(t, err)
	if change("rename", "sites", "directory", "app", preview.Token) == nil {
		t.Fatal("collision")
	}
	requireProjectOK(t, change("delete", "sites", "directory", "", preview.Token))
	if _, err = os.Stat(filepath.Join(p.dir("demo"), "sites")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestEntryRechecksParentAndLock(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	base := p.dir("demo")
	dir := filepath.Join(base, "sub")
	requireProjectOK(t, os.Mkdir(dir, 0755))
	err := p.addEntry(ctx, "demo", "sub", "x", func(stage string) error {
		requireProjectOK(t, os.Rename(dir, dir+"-old"))
		requireProjectOK(t, os.Mkdir(dir, 0755))
		return os.WriteFile(filepath.Join(stage, "x"), nil, 0644)
	})
	if reasonOf(err) != "preview_stale" {
		t.Fatal(err)
	}
	requireProjectOK(t, os.WriteFile(filepath.Join(base, lockFile), nil, 0644))
	_, err = p.ChangeEntry(ctx, "demo", EntryChange{Action: "create", Path: "sub/x", Type: "file"})
	if reasonOf(err) != "locked" {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(dir, "x")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestEntryUpload(t *testing.T) {
	p := exampleProject(t)
	upload := func(parent, manifest string) error {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		requireProjectOK(t, w.WriteField("manifest", manifest))
		f, err := w.CreateFormFile("file_0", "x")
		requireProjectOK(t, err)
		_, err = f.Write([]byte{0, 1, 2})
		requireProjectOK(t, err)
		requireProjectOK(t, w.Close())
		return p.UploadEntry(t.Context(), "demo", parent, multipart.NewReader(&buf, w.Boundary()))
	}
	const folder = `{"entries":[{"path":"d","type":"directory"},{"path":"d/empty","type":"directory"},{"path":"d/x","type":"file","file_index":0}]}`
	const file = `{"entries":[{"path":"x","type":"file","file_index":0}]}`
	requireProjectOK(t, upload(".", folder))
	requireProjectOK(t, upload("d/empty", file))
	if upload(".", folder) == nil || upload("..", file) == nil || upload(".history", file) == nil || upload(".", `{"entries":[{"path":"x","type":"file","file_index":0},{"path":"other","type":"directory"}]}`) == nil {
		t.Fatal("unsafe upload")
	}
	b, err := os.ReadFile(filepath.Join(p.dir("demo"), "d", "empty", "x"))
	if err != nil || !bytes.Equal(b, []byte{0, 1, 2}) {
		t.Fatal(err)
	}
	p.max = 2
	if upload(".", file) == nil {
		t.Fatal("limit")
	}
	if _, err = os.Stat(filepath.Join(p.dir("demo"), "x")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
