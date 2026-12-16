package artifact

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkingDirectoryListing(t *testing.T) {
	p := exampleProject(t)
	requireProjectOK(t, os.MkdirAll(filepath.Join(p.dir("demo"), "conf", "empty"), 0700))
	files, err := p.Files(t.Context(), "demo")
	requireProjectOK(t, err)
	if strings.Join(files.Paths, ",") != "app" || strings.Join(files.Directories, ",") != "conf,conf/empty" {
		t.Fatalf("unexpected listing: %+v", files)
	}
}

func TestEditFileConcurrentSaves(t *testing.T) {
	p := exampleProject(t)
	ctx := t.Context()
	base, err := p.ReadFile(ctx, "demo", "app")
	requireProjectOK(t, err)
	release, err := p.acquire("demo")
	requireProjectOK(t, err)
	_, err = p.SaveFile(ctx, "demo", base)
	release()
	if reasonOf(err) != "template_busy" {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, text := range []string{"first", "second"} {
		go func() {
			change := base
			change.Content = text
			<-start
			_, err := p.SaveFile(ctx, "demo", change)
			results <- err
		}()
	}
	close(start)
	successes := 0
	for range 2 {
		if err = <-results; err == nil {
			successes++
		} else if reasonOf(err) != "template_busy" && reasonOf(err) != "file_changed" {
			t.Fatal(err)
		}
	}
	got, err := p.ReadFile(ctx, "demo", "app")
	requireProjectOK(t, err)
	if successes != 1 || (got.Content != "first" && got.Content != "second") {
		t.Fatal("expected one committed edit")
	}
}

func TestEditUnindexedFile(t *testing.T) {
	p := projectFixture(t, filepath.Join(t.TempDir(), "templates"))
	dir := p.dir("fresh")
	requireProjectOK(t, os.Mkdir(dir, 0700))
	path := filepath.Join(dir, ".env")
	requireProjectOK(t, os.WriteFile(path, nil, 0600))
	file, err := p.ReadFile(t.Context(), "fresh", ".env")
	requireProjectOK(t, err)
	file.Content = strings.Repeat("a", 256<<10)
	file, err = p.SaveFile(t.Context(), "fresh", file)
	requireProjectOK(t, err)
	if len(file.Content) != 256<<10 {
		t.Fatal("unexpected file length")
	}
	// A different file at the same path with identical bytes must invalidate the edit.
	requireProjectOK(t, os.Rename(path, path+".old"))
	requireProjectOK(t, os.WriteFile(path, []byte(file.Content), 0600))
	file.Content = "no"
	if _, err = p.SaveFile(t.Context(), "fresh", file); reasonOf(err) != "file_changed" {
		t.Fatal(err)
	}
	p.block("fresh")
	if _, err = p.Files(t.Context(), "fresh"); reasonOf(err) != "recovery_required" {
		t.Fatal(err)
	}
}

func TestEditRejectsDirectoryLink(t *testing.T) {
	p := exampleProject(t)
	dir := p.dir("demo")
	external := t.TempDir()
	requireProjectOK(t, os.WriteFile(filepath.Join(external, "outside"), []byte("private"), 0600))
	if err := os.Symlink(external, filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := p.ReadFile(t.Context(), "demo", "link/outside"); reasonOf(err) != "unsafe_entry" {
		t.Fatal(err)
	}
	if _, err := p.Files(t.Context(), "demo"); reasonOf(err) != "unsafe_entry" {
		t.Fatal(err)
	}
}
