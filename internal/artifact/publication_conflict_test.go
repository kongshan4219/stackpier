package artifact

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"testing"
)

type atUploadBoundary func()

func (f atUploadBoundary) Read([]byte) (int, error) { f(); return 0, io.EOF }

func TestUploadRechecksWhileReceiving(t *testing.T) {
	for _, change := range []string{"same-size", "empty-directory", "lock", "name-occupied", "disconnect"} {
		t.Run(change, func(t *testing.T) {
			p := exampleProject(t)
			ctx := t.Context()
			name := "demo"
			if change == "name-occupied" {
				name = "new"
			}
			dir := p.dir(name)
			preview, err := p.PreviewUpload(ctx, name)
			requireProjectOK(t, err)
			var wire bytes.Buffer
			writer := multipart.NewWriter(&wire)
			data, err := json.Marshal(uploadManifest{Name: name, Token: preview.Token, Confirm: true,
				Entries: []uploadEntry{{Path: "app", Type: "file", Index: new(0)}}})
			requireProjectOK(t, err)
			requireProjectOK(t, writer.WriteField("manifest", string(data)))
			file, err := writer.CreateFormFile("file_0", "app")
			requireProjectOK(t, err)
			_, err = io.WriteString(file, "candidate")
			requireProjectOK(t, err)
			split := wire.Len() - 1
			requireProjectOK(t, writer.Close())
			app := filepath.Join(dir, "app")
			want := "original"
			var expected projectState
			during := atUploadBoundary(func() {
				// No timing assumptions. The multipart reader needs the last byte before commit.
				if _, err := p.Scan(ctx, name); reasonOf(err) != "template_busy" {
					t.Fatalf("scan while receiving: %v", err)
				}
				switch change {
				case "same-size":
					st, e := os.Stat(app)
					requireProjectOK(t, e)
					want = "modified"
					requireProjectOK(t, os.WriteFile(app, []byte(want), 0644))
					requireProjectOK(t, os.Chtimes(app, st.ModTime(), st.ModTime()))
				case "empty-directory":
					requireProjectOK(t, os.Mkdir(filepath.Join(dir, "new"), 0700))
				case "lock":
					requireProjectOK(t, os.WriteFile(filepath.Join(dir, lockFile), nil, 0600))
				case "name-occupied":
					want = "occupied"
					requireProjectOK(t, os.Mkdir(dir, 0700))
					requireProjectOK(t, os.WriteFile(app, []byte(want), 0644))
				}
				expected, err = p.inspect(ctx, name)
				requireProjectOK(t, err)
			})
			tail := wire.Bytes()[split:]
			reason := "preview_stale"
			if change == "disconnect" {
				tail = nil
				reason = "incomplete_upload"
			}
			stream := io.MultiReader(bytes.NewReader(wire.Bytes()[:split]), during, bytes.NewReader(tail))
			_, err = p.Upload(ctx, multipart.NewReader(stream, writer.Boundary()))
			if reasonOf(err) != reason {
				t.Fatalf("want %s, got %s: %v", reason, reasonOf(err), err)
			}
			actual, err := p.inspect(ctx, name)
			requireProjectOK(t, err)
			content, err := os.ReadFile(app)
			requireProjectOK(t, err)
			pending, err := filepath.Glob(filepath.Join(p.private, "upload-*"))
			requireProjectOK(t, err)
			if string(content) != want || fingerprint(expected) != fingerprint(actual) || len(pending) != 0 {
				t.Fatal("unexpected replacement or staging residue", pending)
			}
			_, err = p.PreviewUpload(ctx, name)
			requireProjectOK(t, err)
		})
	}
}

func TestSnapshotPublicationDoesNotMerge(t *testing.T) {
	for _, occupied := range []bool{true, false} {
		root := t.TempDir()
		src, dst := filepath.Join(root, "stage"), filepath.Join(root, "123")
		requireProjectOK(t, os.Mkdir(src, 0700))
		requireProjectOK(t, os.WriteFile(filepath.Join(src, "app"), []byte("candidate"), 0600))
		requireProjectOK(t, os.Mkdir(dst, 0700))
		if occupied {
			requireProjectOK(t, os.WriteFile(filepath.Join(dst, "app"), []byte("original"), 0600))
		}
		before, err := os.Stat(dst)
		requireProjectOK(t, err)
		if err = durableMove(src, dst); err == nil {
			t.Fatal("overwrote an occupied version directory")
		}
		after, err := os.Stat(dst)
		requireProjectOK(t, err)
		current, err := os.ReadFile(filepath.Join(dst, "app"))
		if !os.SameFile(before, after) || occupied && (err != nil || string(current) != "original") || !occupied && !os.IsNotExist(err) {
			t.Fatal("destination changed", err)
		}
	}
}
