// Compiled by scripts/test-project-boundaries.py with temporary gate and snapshot hooks.
// The first hook runs outside the mutex with the resource still claimed. The
// second runs between staging verification and the final working tree read.
package artifact

import (
	"bytes"
	"database/sql"
	"mime/multipart"
	"os"
	"path/filepath"
	"testing"
)

var gateHook, snapshotHook func(*Projects, string)

func TestAcceptanceGateMatrix(t *testing.T) {
	for _, holder := range []string{"scan", "cleanup", "upload", "delete"} {
		t.Run(holder, func(t *testing.T) {
			p, _ := cleanupFixture(t)
			ctx := t.Context()
			requireProjectOK(t, os.Mkdir(p.dir("other"), 0700))
			requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("other"), "app"), []byte("other"), 0600))
			preview, err := p.PreviewDelete(ctx, "demo")
			requireProjectOK(t, err)
			if preview.Token == "" {
				t.Fatal("missing token")
			}
			token, err := p.PreviewUpload(ctx, "demo")
			requireProjectOK(t, err)
			var wire bytes.Buffer
			writer := multipart.NewWriter(&wire)
			requireProjectOK(t, writer.WriteField("manifest", `{"template_name":"demo","upload_token":"`+token.Token+`","confirm_overwrite":true,"entries":[{"path":"app","type":"file","file_index":0}]}`))
			file, err := writer.CreateFormFile("file_0", "app")
			requireProjectOK(t, err)
			_, err = file.Write([]byte("next"))
			requireProjectOK(t, err)
			requireProjectOK(t, writer.Close())
			actions := map[string]func() error{
				"scan":    func() error { _, e := p.Scan(ctx, "demo"); return e },
				"cleanup": func() error { _, e := p.Cleanup(ctx, "demo"); return e },
				"upload": func() error {
					_, e := p.Upload(ctx, multipart.NewReader(bytes.NewReader(wire.Bytes()), writer.Boundary()))
					return e
				},
				"delete": func() error { return p.DeleteTemplate(ctx, "demo", "demo", preview.Token) },
			}
			executed := false
			gateHook = func(owner *Projects, name string) {
				if owner != p || name != "demo" || executed {
					return
				}
				executed = true
				for next, f := range actions {
					if e := f(); reasonOf(e) != "template_busy" {
						t.Errorf("%s while holding %s: %v", next, holder, e)
					}
				}
				all := runTemplateScan(t, p, "")
				if all.Items[0].Reason != "template_busy" || all.Items[1].Result != "registered" {
					t.Error(all)
				}
			}
			defer func() { p.Close(); gateHook = nil }()
			requireProjectOK(t, actions[holder]())
			if !executed {
				t.Fatal("hook not reached")
			}
		})
	}
}

func TestAcceptanceSnapshotChange(t *testing.T) {
	for _, first := range []bool{true, false} {
		prefix := "next/"
		if first {
			prefix = "first/"
		}
		for _, fault := range []string{"same-size", "add-empty", "remove-empty", "lock"} {
			t.Run(prefix+fault, func(t *testing.T) {
				var p *Projects
				if first {
					p = projectFixture(t, filepath.Join(t.TempDir(), "templates"))
					requireProjectOK(t, os.Mkdir(p.dir("demo"), 0700))
				} else {
					p = exampleProject(t)
				}
				root := p.dir("demo")
				requireProjectOK(t, os.WriteFile(filepath.Join(root, "app"), []byte("changed1"), 0600))
				requireProjectOK(t, os.Mkdir(filepath.Join(root, "empty"), 0700))
				requireProjectOK(t, os.Mkdir(p.dir("other"), 0700))
				requireProjectOK(t, os.WriteFile(filepath.Join(p.dir("other"), "app"), []byte("other"), 0600))
				snapshotHook = func(owner *Projects, name string) {
					if name != "demo" || owner != p {
						return
					}
					// Import may have moved the named directory into UUID storage.
					root := owner.dir(name)
					var err error
					switch fault {
					case "same-size":
						err = os.WriteFile(filepath.Join(root, "app"), []byte("changed2"), 0600)
					case "add-empty":
						err = os.Mkdir(filepath.Join(root, "another"), 0700)
					case "remove-empty":
						err = os.Remove(filepath.Join(root, "empty"))
					case "lock":
						err = os.WriteFile(filepath.Join(root, lockFile), nil, 0600)
					}
					if err != nil {
						t.Errorf("inject %s: %v", fault, err)
					}
				}
				defer func() { p.Close(); snapshotHook = nil }()
				op := runTemplateScan(t, p, "")
				if op.Items[0].Result != "skipped" || op.Items[1].Result != "registered" {
					t.Fatal(op)
				}
				h, e := p.history(t.Context(), "demo")
				requireProjectOK(t, e)
				if first && len(h.Versions) != 0 || !first && len(h.Versions) != 1 {
					t.Fatal("wrong version count")
				}
			})
		}
	}
}

func TestAcceptanceDeleteChanges(t *testing.T) {
	for _, fault := range []string{"content", "register", "cleanup", "move", "replace"} {
		t.Run(fault, func(t *testing.T) {
			p, _ := cleanupFixture(t)
			ctx := t.Context()
			root := p.dir("demo")
			preview, err := p.PreviewDelete(ctx, "demo")
			requireProjectOK(t, err)
			switch fault {
			case "content", "register":
				requireProjectOK(t, os.WriteFile(filepath.Join(root, "app"), []byte("changed"), 0600))
				if fault == "register" {
					requireProjectOK(t, p.register(ctx, "demo", "next", func(*sql.Tx, string) error { return nil }))
				}
			case "cleanup":
				op := waitCleanup(t, p)
				if op.Processed != 3 {
					t.Fatal(op)
				}
			case "move", "replace":
				requireProjectOK(t, os.Rename(root, filepath.Join(t.TempDir(), "elsewhere")))
				if fault == "replace" {
					requireProjectOK(t, os.Mkdir(root, 0700))
					requireProjectOK(t, os.WriteFile(filepath.Join(root, "other"), []byte("stranger"), 0600))
				}
			}
			if e := p.DeleteTemplate(ctx, "demo", "demo", preview.Token); reasonOf(e) != "preview_stale" {
				t.Fatal(fault, e)
			}
			if fault != "move" {
				if _, err := os.Stat(root); err != nil {
					t.Fatal("unexpected deletion")
				}
			}
		})
	}
}
