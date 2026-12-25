package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func createLegacyCombinedArchive(t *testing.T, ctx context.Context, l *Library, plan, batch string, rule Rule, members map[string]string) *Object {
	t.Helper()
	ids := make([]string, 0, len(rule.MemberIDs))
	for _, key := range rule.MemberIDs {
		ids = append(ids, members[key])
	}
	slices.Sort(ids)
	var readers []*Reader
	desc := archiveManifest{FormatVersion: backupFormatVersionV2, Compression: rule.Compression}
	for _, id := range ids {
		r, err := l.openReader(ctx, id, "", "archive")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		readers = append(readers, r)
		desc.Members = append(desc.Members, archiveMember{ID: id, Digest: r.Record.ManifestDigest})
	}
	op := uuid.NewString()
	rel := ".staging/" + op
	dir, err := makePrivateDir(l.primary.path, rel)
	if err != nil {
		t.Fatal(err)
	}
	defer removePrivate(l.primary.path, rel)
	var buf bytes.Buffer
	var gz *gzip.Writer
	var sink io.Writer = &buf
	if rule.Compression == "gzip" {
		gz = gzip.NewWriter(&buf)
		sink = gz
	}
	tw := tar.NewWriter(sink)
	for _, r := range readers {
		if err := writeMember(tw, r, r.Record.ID+"/", true); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if gz != nil {
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	payload := buf.Bytes()
	if err := writePrivate(dir, archiveName(rule.Compression), payload); err != nil {
		t.Fatal(err)
	}
	desc.Size = int64(len(payload))
	desc.SHA256 = libraryDigest(payload)
	raw, err := json.Marshal(desc)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(dir, "manifest.json", raw); err != nil {
		t.Fatal(err)
	}
	o := Object{
		ID:        uuid.NewString(),
		Kind:      "archive",
		StoreID:   l.StoreID(),
		RuleID:    rule.ID,
		BackupIDs: ids,
		Status:    "available",
		Digest:    libraryDigest(raw),
		SizeBytes: desc.Size,
	}
	o.Path = "archives/" + plan + "/" + batch + "/" + rule.ID + "/" + o.ID
	if err := l.publish(ctx, l.primary, op, o, nil); err != nil {
		t.Fatal(err)
	}
	return &o
}

func TestIndependentMultiWorkloadArchiveMemberAndGroupDownload(t *testing.T) {
	for _, compression := range []string{"gzip", "none"} {
		t.Run(compression, func(t *testing.T) {
			ctx := t.Context()
			db, cfg := libraryFixture(t)
			l, err := OpenLibrary(ctx, db, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()

			plan, batch := uuid.NewString(), uuid.NewString()
			workloads := []struct {
				key   string
				name  string
				files map[string][]byte
				dirs  []string
			}{
				{
					key:  "mysql",
					name: "MySQL 生产",
					files: map[string][]byte{
						"dump.sql":    []byte("CREATE TABLE t(id INT);\nINSERT INTO t VALUES (1);\n"),
						"conf/my.cnf": []byte("[mysqld]\nmax_connections=200\n"),
					},
					dirs: []string{"conf", "empty_dir"},
				},
				{
					key:  "nginx",
					name: "MySQL 生产", // Intentionally duplicate display name to verify no collision
					files: map[string][]byte{
						"dump.sql":         []byte("nginx-same-basename-different-content\n"),
						"sites/中文 配置.conf": []byte("server { listen 80; }\n"),
					},
					dirs: []string{"sites", "empty_dir/nested"},
				},
				{
					key:  "redis",
					name: "redis/cache:01",
					files: map[string][]byte{
						"appendonly.aof": []byte("*2\r\n$4\r\nPING\r\n"),
					},
					dirs: nil,
				},
			}

			members := map[string]string{}
			records := map[string]*Record{}
			for _, w := range workloads {
				var entries []Entry
				for _, d := range w.dirs {
					entries = append(entries, Entry{Type: "directory", Path: d, Mode: 0o750})
				}
				for p, content := range w.files {
					entries = append(entries, Entry{
						Type:   "file",
						Path:   p,
						Size:   int64(len(content)),
						SHA256: libraryDigest(content),
						Mode:   0o640,
					})
				}
				src := sampleSource(plan, batch, uuid.NewString())
				src.WorkloadName = w.name
				rec, err := l.Save(ctx, src, entries, func(_ string, idx int, dst io.Writer) error {
					_, e := dst.Write(w.files[entries[idx].Path])
					return e
				})
				if err != nil {
					t.Fatal(err)
				}
				members[w.key] = rec.ID
				records[w.key] = rec
			}

			rule := Rule{
				ID:             uuid.NewString(),
				MemberIDs:      []string{"mysql", "nginx", "redis"},
				Compression:    compression,
				DestinationIDs: []string{"disk"},
			}
			var observed []ProgressObservation
			observedCtx := withProgress(ctx, func(p ProgressObservation, _ bool) { observed = append(observed, p) })
			arch, err := l.Archive(observedCtx, plan, batch, rule, members)
			if err != nil {
				t.Fatal(err)
			}
			doneMembers := map[string]bool{}
			for _, p := range observed {
				if p.Phase == "archiving" && p.BytesDone != nil && p.BytesTotal != nil && *p.BytesDone == *p.BytesTotal {
					doneMembers[p.MemberID] = true
				}
			}
			if len(doneMembers) != len(members) {
				t.Fatalf("missing archive member progress: %+v", doneMembers)
			}
			if arch.Layout != ArchiveLayoutIndependentMembers || arch.Compression != compression {
				t.Fatalf("unexpected archive metadata: %+v", arch)
			}

			// Verify directory contract: manifest.json, members/<id>.tar[.gz], manifests/<id>.json, no payload.tar*
			archDir := filepath.Join(cfg.WorkloadBackupDir, arch.Path)
			if _, err := os.Stat(filepath.Join(archDir, archiveName(compression))); !os.IsNotExist(err) {
				t.Fatalf("legacy payload file must not exist in independent archive")
			}
			detail, err := l.ObjectDetail(ctx, arch.ID)
			if err != nil {
				t.Fatal(err)
			}
			if detail.Layout != ArchiveLayoutIndependentMembers || detail.FormatVersion != archiveFormatVersionIndependent || len(detail.Members) != 3 {
				t.Fatalf("unexpected object detail: %+v", detail)
			}

			// Copy to external destination and verify byte-for-byte match.
			observed = nil
			replica, err := l.Copy(observedCtx, arch.ID, "disk")
			if err != nil {
				t.Fatal(err)
			}
			var copied bool
			for _, p := range observed {
				if p.Phase == "copying" && p.BytesDone != nil && p.BytesTotal != nil && *p.BytesDone == *p.BytesTotal {
					copied = true
				}
			}
			if !copied {
				t.Fatalf("copy count did not converge")
			}
			copyDir := filepath.Join(cfg.BackupDestinations[0].Path, replica.Path)
			for _, rel := range []string{"manifest.json"} {
				a, _ := os.ReadFile(filepath.Join(archDir, rel))
				b, _ := os.ReadFile(filepath.Join(copyDir, rel))
				if !bytes.Equal(a, b) {
					t.Fatalf("copy mismatch for %s", rel)
				}
			}

			// Delete primary originals in DB so single-member & group downloads must read from archive/copy only.
			for _, rec := range records {
				if _, err := db.ExecContext(ctx, "UPDATE backup_objects SET status='deleted' WHERE id=?", rec.Objects[0].ID); err != nil {
					t.Fatal(err)
				}
			}

			// 1. Single-member direct download from both archive and copy.
			seenFilenames := map[string]bool{}
			for _, w := range workloads {
				rec := records[w.key]
				for _, objID := range []string{arch.ID, replica.ID} {
					preview, err := l.PreviewDownload(ctx, rec.ID, DownloadInput{ObjectID: objID, Mode: DownloadModeArchiveMember})
					if err != nil {
						t.Fatalf("preview %s/%s: %v", w.key, objID, err)
					}
					scope := preview["scope"].(map[string]any)
					if scope["download_mode"] != DownloadModeArchiveMember || scope["archive_layout"] != ArchiveLayoutIndependentMembers {
						t.Fatalf("unexpected preview scope: %+v", scope)
					}
					wantExt := memberArchiveExt(compression)
					gotName := scope["download_filename"].(string)
					if !strings.HasSuffix(gotName, wantExt) {
						t.Fatalf("filename %q does not end with %q", gotName, wantExt)
					}
					if objID == arch.ID {
						if seenFilenames[gotName] {
							t.Fatalf("duplicate member filename %q across workloads", gotName)
						}
						seenFilenames[gotName] = true
					}
					persisted, err := os.ReadFile(filepath.Join(archDir, memberArchivePath(rec.ID, compression)))
					if err != nil {
						t.Fatal(err)
					}
					var out bytes.Buffer
					var gotTarget DownloadTarget
					err = l.Download(ctx, rec.ID, DownloadInput{ObjectID: objID, Mode: DownloadModeArchiveMember, Token: preview["confirm_token"].(string)}, func(target DownloadTarget) io.Writer {
						gotTarget = target
						staged, e := os.ReadDir(filepath.Join(cfg.WorkloadBackupDir, ".staging"))
						if e != nil || len(staged) != 0 {
							t.Fatalf("member download touched .staging: %v %v", staged, e)
						}
						return &out
					})
					if err != nil {
						t.Fatalf("download member %s/%s: %v", w.key, objID, err)
					}
					if gotTarget.SizeBytes != int64(len(persisted)) || !bytes.Equal(out.Bytes(), persisted) {
						t.Fatalf("member download bytes mismatch for %s/%s: got=%d want=%d", w.key, objID, out.Len(), len(persisted))
					}

					// Unpack member archive independently and verify ONLY this workload's files/dirs exist.
					var trSrc io.Reader = bytes.NewReader(out.Bytes())
					if compression == "gzip" {
						gz, e := gzip.NewReader(trSrc)
						if e != nil {
							t.Fatal(e)
						}
						defer gz.Close()
						trSrc = gz
					}
					tr := tar.NewReader(trSrc)
					gotFiles := map[string][]byte{}
					gotDirs := map[string]bool{}
					for {
						h, e := tr.Next()
						if e == io.EOF {
							break
						}
						if e != nil {
							t.Fatal(e)
						}
						if strings.Contains(h.Name, "manifest.json") {
							t.Fatalf("management metadata leaked into member tar: %s", h.Name)
						}
						if h.Typeflag == tar.TypeDir {
							gotDirs[strings.TrimSuffix(h.Name, "/")] = true
						} else {
							body, _ := io.ReadAll(tr)
							gotFiles[h.Name] = body
						}
					}
					if len(gotFiles) != len(w.files) {
						t.Fatalf("member %s file count = %d, want %d", w.key, len(gotFiles), len(w.files))
					}
					for p, want := range w.files {
						if !bytes.Equal(gotFiles[p], want) {
							t.Fatalf("member %s file %s mismatch", w.key, p)
						}
					}
					for _, d := range w.dirs {
						if !gotDirs[d] {
							t.Fatalf("member %s missing empty dir %s", w.key, d)
						}
					}
				}
			}

			// 2. Whole-group streaming .tar download from both archive and copy.
			for _, objID := range []string{arch.ID, replica.ID} {
				preview, err := l.PreviewObjectDownload(ctx, objID)
				if err != nil {
					t.Fatal(err)
				}
				scope := preview["scope"].(map[string]any)
				if scope["download_filename"] != arch.ID+".tar" || scope["download_format"] != DownloadFormatTar {
					t.Fatalf("unexpected group preview scope: %+v", scope)
				}
				var out bytes.Buffer
				var gotTarget DownloadTarget
				err = l.DownloadObject(ctx, objID, ObjectDownloadInput{Token: preview["confirm_token"].(string)}, func(target DownloadTarget) io.Writer {
					gotTarget = target
					staged, e := os.ReadDir(filepath.Join(cfg.WorkloadBackupDir, ".staging"))
					if e != nil || len(staged) != 0 {
						t.Fatalf("group download touched .staging: %v %v", staged, e)
					}
					return &out
				})
				if err != nil {
					t.Fatal(err)
				}
				if gotTarget.ContentType != "application/x-tar" || gotTarget.SizeBytes != -1 {
					t.Fatalf("unexpected group target: %+v", gotTarget)
				}
				tr := tar.NewReader(bytes.NewReader(out.Bytes()))
				seen := map[string][]byte{}
				for {
					h, e := tr.Next()
					if e == io.EOF {
						break
					}
					if e != nil {
						t.Fatal(e)
					}
					body, _ := io.ReadAll(tr)
					seen[h.Name] = body
				}
				if len(seen) != 1+3*2 {
					t.Fatalf("group tar entry count = %d, want 7", len(seen))
				}
				for _, id := range arch.BackupIDs {
					wantMember, _ := os.ReadFile(filepath.Join(archDir, memberArchivePath(id, compression)))
					if !bytes.Equal(seen[memberArchivePath(id, compression)], wantMember) {
						t.Fatalf("group tar inner member %s differs from persisted file", id)
					}
					wantManifest, _ := os.ReadFile(filepath.Join(archDir, memberManifestPath(id)))
					if !bytes.Equal(seen[memberManifestPath(id)], wantManifest) {
						t.Fatalf("group tar inner manifest %s differs", id)
					}
				}
			}

			// 3. Single-member restore isolation from copy when original is missing.
			for _, w := range workloads {
				rec := records[w.key]
				rd, err := l.openReader(ctx, rec.ID, replica.ID, "restore")
				if err != nil {
					t.Fatalf("restore open %s: %v", w.key, err)
				}
				for p, want := range w.files {
					f, e := rd.OpenFile("payload", p)
					if e != nil {
						rd.Close()
						t.Fatalf("restore read %s/%s: %v", w.key, p, e)
					}
					got, _ := io.ReadAll(f)
					f.Close()
					if !bytes.Equal(got, want) {
						rd.Close()
						t.Fatalf("restore content mismatch %s/%s", w.key, p)
					}
				}
				if err := rd.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestLegacyCombinedArchiveCompatibilityAndMixedLayoutFailClosed(t *testing.T) {
	ctx := t.Context()
	db, cfg := libraryFixture(t)
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	plan, batch := uuid.NewString(), uuid.NewString()
	r1, err := sampleSave(ctx, l, sampleSource(plan, batch, uuid.NewString()), "legacy-A")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := sampleSave(ctx, l, sampleSource(plan, batch, uuid.NewString()), "legacy-B")
	if err != nil {
		t.Fatal(err)
	}
	rule := Rule{ID: uuid.NewString(), MemberIDs: []string{"a", "b"}, Compression: "gzip", DestinationIDs: []string{"disk"}}
	legacy := createLegacyCombinedArchive(t, ctx, l, plan, batch, rule, map[string]string{"a": r1.ID, "b": r2.ID})

	// Legacy archive can be verified, copied, read, business-file downloaded (zero staging), and group-downloaded.
	if _, err := l.verifyObject(ctx, *legacy, "", ""); err != nil {
		t.Fatalf("verify legacy archive: %v", err)
	}
	legacyCopy, err := l.Copy(ctx, legacy.ID, "disk")
	if err != nil {
		t.Fatalf("copy legacy archive: %v", err)
	}
	if legacyCopy.Layout != ArchiveLayoutCombinedLegacy {
		t.Fatalf("expected combined_legacy layout, got %q", legacyCopy.Layout)
	}

	// Single archive_member mode must reject legacy combined archive.
	pMember, err := l.PreviewDownload(ctx, r1.ID, DownloadInput{ObjectID: legacy.ID, Mode: DownloadModeArchiveMember})
	if err != nil {
		t.Fatal(err)
	}
	if pMember["confirm_token"] != nil {
		t.Fatal("archive_member mode must not confirm legacy combined archive")
	}

	// Business-file download (#20) from legacy archive still works with zero staging.
	pFiles, err := l.PreviewDownload(ctx, r1.ID, DownloadInput{ObjectID: legacy.ID})
	if err != nil {
		t.Fatal(err)
	}
	var rawOut bytes.Buffer
	err = l.Download(ctx, r1.ID, DownloadInput{ObjectID: legacy.ID, Token: pFiles["confirm_token"].(string)}, func(target DownloadTarget) io.Writer {
		staged, e := os.ReadDir(filepath.Join(cfg.WorkloadBackupDir, ".staging"))
		if e != nil || len(staged) != 0 {
			t.Fatalf("legacy download used .staging: %v %v", staged, e)
		}
		return &rawOut
	})
	if err != nil || rawOut.String() != "legacy-A" {
		t.Fatalf("legacy business-file download failed: %q %v", rawOut.String(), err)
	}

	// Whole-group download on legacy archive streams the exact legacy payload.tar.gz.
	pGroup, err := l.PreviewObjectDownload(ctx, legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	var groupOut bytes.Buffer
	err = l.DownloadObject(ctx, legacy.ID, ObjectDownloadInput{Token: pGroup["confirm_token"].(string)}, func(target DownloadTarget) io.Writer {
		return &groupOut
	})
	if err != nil {
		t.Fatalf("legacy group download failed: %v", err)
	}
	wantLegacy, _ := os.ReadFile(filepath.Join(cfg.WorkloadBackupDir, legacy.Path, "payload.tar.gz"))
	if !bytes.Equal(groupOut.Bytes(), wantLegacy) {
		t.Fatal("legacy group download bytes mismatch")
	}

	// Mixed layout fail-closed: adding a "members" directory to a legacy archive must fail verification.
	mixedDir := filepath.Join(cfg.WorkloadBackupDir, legacy.Path, "members")
	if err := os.Mkdir(mixedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := l.verifyObject(ctx, *legacy, "", ""); err == nil {
		t.Fatal("mixed layout (legacy + members dir) must fail closed")
	}
	_ = os.Remove(mixedDir)

	// New independent archive coexisting with legacy archive in the same library.
	plan2, batch2 := uuid.NewString(), uuid.NewString()
	r3, err := sampleSave(ctx, l, sampleSource(plan2, batch2, uuid.NewString()), "v3-A")
	if err != nil {
		t.Fatal(err)
	}
	archV3, err := l.Archive(ctx, plan2, batch2, Rule{ID: uuid.NewString(), MemberIDs: []string{"a"}, Compression: "gzip"}, map[string]string{"a": r3.ID})
	if err != nil {
		t.Fatal(err)
	}
	// Adding legacy payload.tar.gz to v3 archive must fail closed.
	extraLegacy := filepath.Join(cfg.WorkloadBackupDir, archV3.Path, "payload.tar.gz")
	if err := os.WriteFile(extraLegacy, []byte("bogus"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.verifyObject(ctx, *archV3, "", ""); err == nil {
		t.Fatal("mixed layout (v3 + payload.tar.gz) must fail closed")
	}
	_ = os.Remove(extraLegacy)

	// Adding an undeclared extra file inside v3 members/ must fail closed.
	extraMember := filepath.Join(cfg.WorkloadBackupDir, archV3.Path, "members", "rogue.tar.gz")
	if err := os.WriteFile(extraMember, []byte("rogue"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.verifyObject(ctx, *archV3, "", ""); err == nil {
		t.Fatal("undeclared file in v3 members/ must fail closed")
	}
}

func TestIndependentArchiveCorruptionAbortsAndReleasesRefs(t *testing.T) {
	ctx := t.Context()
	db, cfg := libraryFixture(t)
	l, err := OpenLibrary(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	plan, batch := uuid.NewString(), uuid.NewString()
	r1, err := sampleSave(ctx, l, sampleSource(plan, batch, uuid.NewString()), strings.Repeat("member-1-", 8192))
	if err != nil {
		t.Fatal(err)
	}
	r2, err := sampleSave(ctx, l, sampleSource(plan, batch, uuid.NewString()), strings.Repeat("member-2-", 8192))
	if err != nil {
		t.Fatal(err)
	}
	rule := Rule{ID: uuid.NewString(), MemberIDs: []string{"a", "b"}, Compression: "gzip"}
	arch, err := l.Archive(ctx, plan, batch, rule, map[string]string{"a": r1.ID, "b": r2.ID})
	if err != nil {
		t.Fatal(err)
	}

	// A sibling's original manifest body is not required for single-member
	// download, but must block a download of the entire group.
	siblingManifest := filepath.Join(cfg.WorkloadBackupDir, arch.Path, memberManifestPath(r2.ID))
	manifestBytes, err := os.ReadFile(siblingManifest)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(siblingManifest, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	healthy, err := l.PreviewDownload(ctx, r1.ID, DownloadInput{ObjectID: arch.ID, Mode: DownloadModeArchiveMember})
	if err != nil || healthy["confirm_token"] == nil {
		t.Fatalf("healthy member must not depend on sibling manifest contents: %v %v", healthy, err)
	}
	if err = l.Download(ctx, r1.ID, DownloadInput{ObjectID: arch.ID, Mode: DownloadModeArchiveMember, Token: healthy["confirm_token"].(string)}, func(DownloadTarget) io.Writer { return io.Discard }); err != nil {
		t.Fatal(err)
	}
	blocked, err := l.PreviewObjectDownload(ctx, arch.ID)
	if err != nil || blocked["confirm_token"] != nil {
		t.Fatalf("damaged group manifest must block group preview: %v %v", blocked, err)
	}
	if err = os.WriteFile(siblingManifest, manifestBytes, 0600); err != nil {
		t.Fatal(err)
	}

	// Corrupt member 2 mid-stream (same length, flipped byte) -> group download must fail and release refs.
	m2Path := filepath.Join(cfg.WorkloadBackupDir, arch.Path, memberArchivePath(r2.ID, "gzip"))
	origBytes, err := os.ReadFile(m2Path)
	if err != nil {
		t.Fatal(err)
	}
	corruptBytes := slices.Clone(origBytes)
	corruptBytes[len(corruptBytes)/2] ^= 0xff
	if err := os.WriteFile(m2Path, corruptBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Member 1 direct download still succeeds (isolated from member 2!).
	p1, err := l.PreviewDownload(ctx, r1.ID, DownloadInput{ObjectID: arch.ID, Mode: DownloadModeArchiveMember})
	if err != nil {
		t.Fatal(err)
	}
	var m1Out bytes.Buffer
	if err := l.Download(ctx, r1.ID, DownloadInput{ObjectID: arch.ID, Mode: DownloadModeArchiveMember, Token: p1["confirm_token"].(string)}, func(DownloadTarget) io.Writer { return &m1Out }); err != nil {
		t.Fatalf("healthy member 1 should remain downloadable when sibling is corrupt: %v", err)
	}

	// Member 2 direct download MUST fail without writing the final byte.
	p2, err := l.PreviewDownload(ctx, r2.ID, DownloadInput{ObjectID: arch.ID, Mode: DownloadModeArchiveMember})
	if err != nil {
		t.Fatal(err)
	}
	var m2Out bytes.Buffer
	err = l.Download(ctx, r2.ID, DownloadInput{ObjectID: arch.ID, Mode: DownloadModeArchiveMember, Token: p2["confirm_token"].(string)}, func(DownloadTarget) io.Writer { return &m2Out })
	if err == nil || m2Out.Len() >= len(origBytes) {
		t.Fatalf("corrupt member 2 download must abort before final byte: len=%d/%d err=%v", m2Out.Len(), len(origBytes), err)
	}

	// Whole-group download MUST fail without completing TAR EOF.
	pg, err := l.PreviewObjectDownload(ctx, arch.ID)
	if err != nil {
		t.Fatal(err)
	}
	var groupOut bytes.Buffer
	err = l.DownloadObject(ctx, arch.ID, ObjectDownloadInput{Token: pg["confirm_token"].(string)}, func(DownloadTarget) io.Writer { return &groupOut })
	if err == nil {
		t.Fatal("group download with corrupt member 2 must fail")
	}

	// All backup_refs must be released.
	var refs int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM backup_refs").Scan(&refs); err != nil || refs != 0 {
		t.Fatalf("backup_refs leaked: %d %v", refs, err)
	}
}

// Independent archives must reject inconsistent metadata without opening the
// compressed bodies of unrelated members. A previously issued token must not
// authorize a download after the source layout changes.
func TestIndependentArchiveMetadataFailClosed(t *testing.T) {
	for _, kind := range []string{"archive", "copy"} {
		for _, fault := range []string{"manifest_tampered", "manifest_missing", "undeclared_member"} {
			t.Run(kind+"/"+fault, func(t *testing.T) {
				ctx := t.Context()
				db, cfg := libraryFixture(t)
				l, err := OpenLibrary(ctx, db, cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer l.Close()
				plan, batch := uuid.NewString(), uuid.NewString()
				r, err := sampleSave(ctx, l, sampleSource(plan, batch, uuid.NewString()), "selected")
				if err != nil {
					t.Fatal(err)
				}
				a, err := l.Archive(ctx, plan, batch, Rule{ID: uuid.NewString(), MemberIDs: []string{"a"}, Compression: "gzip"}, map[string]string{"a": r.ID})
				if err != nil {
					t.Fatal(err)
				}
				source, dir := a, filepath.Join(cfg.WorkloadBackupDir, a.Path)
				if kind == "copy" {
					source, err = l.Copy(ctx, a.ID, "disk")
					if err != nil {
						t.Fatal(err)
					}
					dir = filepath.Join(cfg.BackupDestinations[0].Path, source.Path)
				}
				in := DownloadInput{ObjectID: source.ID, Mode: DownloadModeArchiveMember}
				p, err := l.PreviewDownload(ctx, r.ID, in)
				if err != nil || p["confirm_token"] == nil {
					t.Fatalf("healthy preview: %v %v", p, err)
				}
				in.Token = p["confirm_token"].(string)
				gp, err := l.PreviewObjectDownload(ctx, source.ID)
				if err != nil || gp["confirm_token"] == nil {
					t.Fatalf("healthy group preview: %v %v", gp, err)
				}
				switch fault {
				case "manifest_tampered":
					err = os.WriteFile(filepath.Join(dir, memberManifestPath(r.ID)), []byte("{}"), 0600)
				case "manifest_missing":
					err = os.Remove(filepath.Join(dir, memberManifestPath(r.ID)))
				case "undeclared_member":
					err = os.WriteFile(filepath.Join(dir, "members", "rogue.tar.gz"), []byte("unknown"), 0600)
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err = l.verifyObject(ctx, *source, "", ""); err == nil {
					t.Fatal("full verify accepted invalid archive")
				}
				assertBlocked := func(p map[string]any, err error) {
					t.Helper()
					if err != nil {
						t.Fatalf("preview must return blockers: %v", err)
					}
					blockers, ok := p["blockers"].([]map[string]any)
					if p["confirm_token"] != nil || !ok || len(blockers) != 1 || blockers[0]["reason"] != "source_unverified" {
						t.Errorf("expected source_unverified and no token, got %v", p)
					}
				}
				assertBlocked(l.PreviewDownload(ctx, r.ID, in))
				assertBlocked(l.PreviewDownload(ctx, r.ID, DownloadInput{ObjectID: source.ID}))
				assertBlocked(l.PreviewObjectDownload(ctx, source.ID))
				var started bool
				begin := func(DownloadTarget) io.Writer {
					started = true
					return io.Discard
				}
				if err = l.Download(ctx, r.ID, in, begin); libraryReason(err) != "source_unverified" || started {
					t.Errorf("stale token authorized member: started=%v err=%v", started, err)
				}
				started = false
				if err = l.DownloadObject(ctx, source.ID, ObjectDownloadInput{Token: gp["confirm_token"].(string)}, begin); libraryReason(err) != "source_unverified" || started {
					t.Errorf("stale token authorized group: started=%v err=%v", started, err)
				}
				if kind == "archive" {
					if _, err = l.Copy(ctx, a.ID, "disk"); libraryReason(err) != "source_unverified" {
						t.Errorf("copy must reject invalid source: %v", err)
					}
					var copies int
					if err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM backup_objects WHERE kind='copy' AND parent_id=? AND status='available'", a.ID).Scan(&copies); err != nil || copies != 0 {
						t.Errorf("unexpected available copies: %d %v", copies, err)
					}
				}
				var refs int
				if err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM backup_refs").Scan(&refs); err != nil || refs != 0 {
					t.Errorf("leaked refs: %d %v", refs, err)
				}
			})
		}
	}
}
