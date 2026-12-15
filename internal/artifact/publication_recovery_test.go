package artifact

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/google/uuid"
)

func TestSnapshotPublishedBeforeIndexCommit(t *testing.T) {
	for _, base := range []string{"data/artifacts", "custom/templates"} {
		for _, first := range []bool{true, false} {
			for _, edit := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/first=%t/edit=%t", base, first, edit), func(t *testing.T) {
					ctx := t.Context()
					p := projectFixture(t, filepath.Join(t.TempDir(), base))
					dir := p.dir("demo")
					requireProjectOK(t, os.Mkdir(dir, 0700))
					app := filepath.Join(dir, "app")
					count := 0
					if !first {
						requireProjectOK(t, os.WriteFile(app, []byte("previous"), 0644))
						requireProjectOK(t, p.register(ctx, "demo", uuid.NewString(), func(*sql.Tx, string) error { return nil }))
						app = filepath.Join(p.dir("demo"), "app")
						count++
					}
					requireProjectOK(t, os.WriteFile(app, []byte("published"), 0644))
					op := Scan{
						ID: uuid.NewString(), Kind: "scan_all", Status: "running", Total: new(2), Counts: map[string]int{},
						Items: []scanItem{{Name: "demo", Result: "running"}, {Name: "next", Result: "not_started"}},
					}
					requireProjectOK(t, op.save(ctx, p.db))
					rollback := errors.New("interrupt before index commit")
					err := p.register(ctx, "demo", op.ID, func(tx *sql.Tx, result string) error {
						if result != "registered" {
							t.Fatal(result)
						}
						return rollback
					})
					if !errors.Is(err, rollback) {
						t.Fatal(err)
					}
					checkRows := func(want int) {
						t.Helper()
						var n int
						requireProjectOK(t, p.db.QueryRow("SELECT count(*) FROM template_versions WHERE template_id=(SELECT template_id FROM project_templates WHERE template_name='demo')").Scan(&n))
						if n != want {
							t.Fatalf("%d rows, want %d", n, want)
						}
					}
					checkRows(count)
					h, err := p.history(ctx, "demo")
					requireProjectOK(t, err)
					if len(h.Versions) != count+1 {
						t.Fatal(h)
					}
					v := h.latest()
					dir = p.dir("demo")
					app = filepath.Join(dir, "app")
					snapshot := filepath.Join(dir, historyDir, strconv.FormatInt(v.Number, 10), "app")
					if edit {
						requireProjectOK(t, os.WriteFile(app, []byte("edited"), 0644))
					}
					for range 2 {
						p = restartProjects(t, p)
						checkRows(count + 1)
						item, err := p.Operation(ctx, op.ID)
						requireProjectOK(t, err)
						if item.Status != "interrupted" || item.Processed != 0 || item.Items[0].Result != "interrupted" || item.Items[1].Result != "not_started" {
							t.Fatal(item)
						}
						current, err := p.inspect(ctx, "demo")
						requireProjectOK(t, err)
						data, err := os.ReadFile(snapshot)
						requireProjectOK(t, err)
						if current.History.latest().Number != v.Number || current.History.latest().Digest != v.Digest || current.changed() != edit || string(data) != "published" {
							t.Fatal("published snapshot or working tree changed")
						}
					}
					requireProjectOK(t, p.register(ctx, "demo", uuid.NewString(), func(tx *sql.Tx, result string) error {
						if edit && result != "registered" || !edit && result != "unchanged" {
							t.Fatal(result)
						}
						return nil
					}))
					if edit {
						app = filepath.Join(p.dir("demo"), "app")
						count++
					}
					checkRows(count + 1)
				})
			}
		}
	}
}

// Reconstruct a crash between the durable move and its journal update using
// the actual move list, identities, files and record produced by replace.
func TestUploadMoveBoundaries(t *testing.T) {
	for _, auto := range []bool{false, true} {
		for _, point := range []string{"backup", "install", "before_commit", "restoring", "committed", "cleaning", "create_before", "create_moved", "create_committed"} {
			t.Run(fmt.Sprintf("auto=%t/%s", auto, point), func(t *testing.T) {
				ctx := t.Context()
				p, _ := cleanupFixture(t)
				name := "demo"
				create := point == "create_before" || point == "create_moved" || point == "create_committed"
				if create {
					name = "fresh"
				}
				id := uuid.NewString()
				dir := filepath.Join(p.private, "upload-"+id)
				stage := filepath.Join(dir, "new")
				requireProjectOK(t, os.MkdirAll(stage, 0700))
				root := p.dir(name)
				op := uploadRecord{ID: id, Name: name, dir: dir}
				if !create {
					requireProjectOK(t, os.WriteFile(filepath.Join(root, "app"), []byte("unregistered"), 0600))
					requireProjectOK(t, os.Mkdir(filepath.Join(root, "empty"), 0750))
					requireProjectOK(t, os.WriteFile(filepath.Join(root, "same"), []byte("same"), 0644))
					if auto {
						requireProjectOK(t, createMarker(filepath.Join(root, scanFile)))
					}
					old, err := p.inspect(ctx, name)
					requireProjectOK(t, err)
					op.Old, op.History = old.Work, fingerprint(old.History)
				} else if auto {
					requireProjectOK(t, createMarker(filepath.Join(stage, scanFile)))
				}
				requireProjectOK(t, os.WriteFile(filepath.Join(stage, "app"), []byte("replacement"), 0644))
				requireProjectOK(t, os.Mkdir(filepath.Join(stage, "other"), 0700))
				requireProjectOK(t, os.WriteFile(filepath.Join(stage, "empty"), []byte("file"), 0644))
				requireProjectOK(t, os.WriteFile(filepath.Join(stage, "same"), []byte("same"), 0644))
				next, err := p.readTree(ctx, stage, working, "")
				requireProjectOK(t, err)
				op.New = next
				requireProjectOK(t, p.replace(ctx, &op))
				if op.Phase != "committed" {
					t.Fatal(op.Phase)
				}
				committed := point == "committed" || point == "cleaning" || point == "create_committed"
				if point == "cleaning" {
					requireProjectOK(t, os.Remove(filepath.Join(dir, "old", "app")))
				}
				if !committed {
					cut := len(op.Moves)
					phase := "replacing"
					switch point {
					case "backup", "install":
						// Stop halfway through the moves in this direction.
						start := slices.IndexFunc(op.Moves, func(m uploadMove) bool { return m.Direction == "install" })
						if start < 2 || len(op.Moves)-start < 2 {
							t.Fatal("need multiple backup and install moves")
						}
						cut = start / 2
						if point == "install" {
							cut = start + (len(op.Moves)-start)/2
						}
					case "create_before":
						cut = 0
					case "restoring":
						cut--
						phase = "restoring"
					}
					for i := len(op.Moves) - 1; i >= cut; i-- {
						src, dst, err := p.movePaths(&op, op.Moves[i])
						requireProjectOK(t, err)
						requireProjectOK(t, durableMove(dst, src))
						op.Moves[i].State = ""
					}
					switch point {
					case "backup", "install", "create_moved":
						op.Moves[cut-1].State = "moving"
					case "create_before":
						op.Moves[0].State = "moving"
					case "restoring":
						op.Moves[cut].State = "restoring"
					}
					requireProjectOK(t, op.save(phase))
				}
				for range 2 {
					p = restartProjects(t, p)
					if _, err = os.Stat(dir); !os.IsNotExist(err) || p.blocked[name] != "" {
						t.Fatalf("incomplete recovery: %v %v", err, p.blocked)
					}
					if create && !committed {
						if _, err = os.Stat(root); !os.IsNotExist(err) {
							t.Fatal("uncommitted new template retained")
						}
						continue
					}
					current, err := p.inspect(ctx, name)
					requireProjectOK(t, err)
					want := op.Old
					if committed {
						want = op.New
					}
					if !slices.Equal(current.Work.Entries, want.Entries) || current.Work.Auto != auto || current.Work.Locked {
						t.Fatal("content, permissions or markers changed")
					}
					if !create && fingerprint(current.History) != op.History || create && current.History.latest() != nil {
						t.Fatal("unexpected history change")
					}
				}
			})
		}
	}
}
