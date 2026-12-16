package material

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/kongshan4219/stackpier/internal/store"
	"golang.org/x/sys/unix"
)

type crashScenario struct {
	Dir, Root, Point string
	Op               Operation
	Input            Input
}

func TestLinuxProcessCrash(t *testing.T) {
	if os.Getenv("STACKPIER_TEST_CERT_WORKER") == "1" {
		var x crashScenario
		if err := json.NewDecoder(os.Stdin).Decode(&x); err != nil {
			t.Fatal(err)
		}
		db, err := store.Open(t.Context(), filepath.Join(x.Dir, "data.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		s := New(db, x.Dir)
		s.Roots = x509.NewCertPool()
		if !s.Roots.AppendCertsFromPEM([]byte(x.Root)) {
			t.Fatal("fixture root missing")
		}
		s.checkpoint = func(stage string) error {
			if stage == x.Point {
				return unix.Kill(os.Getpid(), unix.SIGKILL)
			}
			return nil
		}
		if strings.HasPrefix(x.Point, "key_") || x.Point == "probe_ready" {
			if err = s.SaveKey("order", x.Op.RunID, []byte("worker-key")); err == nil {
				err = s.DeleteKey("order", x.Op.RunID)
			}
		} else if x.Point == "detach" || x.Point == "remove_version" || x.Point == "erased" {
			err = s.Delete(t.Context(), x.Op)
		} else {
			_, err = s.Publish(t.Context(), x.Op, "acme", x.Input)
		}
		t.Fatalf("did not reach %s: %v", x.Point, err)
	}
	for _, point := range []string{"history", "candidate", "intent", "exchange", "confirm", "committed", "detach", "remove_version", "erased", "key_reserved", "key_saved", "key_unlinked", "probe_ready"} {
		t.Run(point, func(t *testing.T) {
			s, ca, id := publisher(t)
			old := ca.input(t, 1, nil, nil)
			if _, err := s.Publish(t.Context(), operation(t, s, id), "acme", old); err != nil {
				t.Fatal(err)
			}
			input := ca.input(t, 2, nil, nil)
			op := operation(t, s, id)
			raw, err := json.Marshal(crashScenario{s.data, pemCert(ca.ca), point, op, input})
			if err != nil {
				t.Fatal(err)
			}
			if err = s.db.Close(); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestLinuxProcessCrash$")
			cmd.Stdin = bytes.NewReader(raw)
			cmd.Env = append(os.Environ(), "STACKPIER_TEST_CERT_WORKER=1")
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != unix.SIGKILL {
				t.Fatalf("worker %v %s", err, output)
			}
			db, err := store.Open(t.Context(), filepath.Join(s.data, "data.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			next := New(db, s.data)
			next.Roots = s.Roots
			if strings.HasPrefix(point, "key_") || point == "probe_ready" {
				for range 2 {
					if err = New(db, s.data).Initialize(); err != nil {
						t.Fatal(err)
					}
					if _, err = VerifyCurrent(t.Context(), db, s.data); err != nil {
						t.Fatal(err)
					}
				}
				return
			}
			vid, err := next.Recover(t.Context(), op.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if vid == "" {
				if _, _, e := next.Inspect(t.Context(), "", op.Directory); e != nil {
					t.Fatalf("removal incomplete %v", e)
				}
			} else {
				assertPublished(t, next, id, vid, input)
			}
			if _, err = next.Recover(t.Context(), op.RunID); err != nil {
				t.Fatal("repeat recovery", err)
			}
			d, err := next.dir(false, staging)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if entries, e := d.names(); e != nil || len(entries) != 0 {
				t.Fatalf("left recovery files %v", e)
			}
		})
	}
}

func TestLinuxFullDisk(t *testing.T) {
	path := os.Getenv("STACKPIER_TEST_CERT_TMPFS")
	if path == "" {
		t.Skip("supply an empty 8-64 MiB isolated tmpfs via STACKPIER_TEST_CERT_TMPFS")
	}
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		t.Fatal(err)
	}
	size := st.Blocks * uint64(st.Bsize)
	entries, err := os.ReadDir(path)
	if err != nil || !filepath.IsAbs(path) || st.Type != unix.TMPFS_MAGIC || size < 8<<20 || size > 64<<20 || len(entries) != 0 {
		t.Fatal("expected a dedicated empty 8-64 MiB tmpfs")
	}
	dir, err := os.MkdirTemp(path, "cert-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	s, ca, id := publisher(t)
	// Keep the SQLite journal on the primary disk while filling the actual
	// certificate filesystem, to force a short write on a candidate PEM.
	if err = copyTree(filepath.Join(s.data, master), filepath.Join(dir, master)); err != nil {
		t.Fatal(err)
	}
	s = New(s.db, dir)
	s.Roots = x509.NewCertPool()
	s.Roots.AddCert(ca.ca)
	if err = s.Initialize(); err != nil {
		t.Fatal(err)
	}
	old, next := ca.input(t, 1, nil, nil), ca.input(t, 2, nil, nil)
	first, err := s.Publish(t.Context(), operation(t, s, id), "acme", old)
	if err != nil {
		t.Fatal(err)
	}
	op := operation(t, s, id)
	filler, err := os.CreateTemp(dir, "space-")
	if err != nil {
		t.Fatal(err)
	}
	defer filler.Close()
	s.checkpoint = func(stage string) error {
		if stage != "before_write" {
			return nil
		}
		data := make([]byte, 1<<20)
		for i := 0; i <= 64; i++ {
			if _, err := filler.Write(data); err != nil {
				if errors.Is(err, unix.ENOSPC) {
					return nil
				}
				return err
			}
		}
		return fmt.Errorf("failed to fill isolated filesystem")
	}
	if _, err = s.Publish(t.Context(), op, "acme", next); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("expected ENOSPC: %v", err)
	}
	assertPublished(t, s, id, first, old)
	if err = filler.Truncate(0); err != nil {
		t.Fatal(err)
	}
	s.checkpoint = nil
	second, err := s.Recover(t.Context(), op.RunID)
	if err != nil {
		t.Fatal(err)
	}
	assertPublished(t, s, id, second, next)
}

func TestLinuxPinnedReaderAndPathConflict(t *testing.T) {
	s, ca, id := publisher(t)
	old, next := ca.input(t, 1, nil, nil), ca.input(t, 2, nil, nil)
	if _, err := s.Publish(t.Context(), operation(t, s, id), "acme", old); err != nil {
		t.Fatal(err)
	}
	root, err := s.dir(false)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	pinned, err := root.sub("example.com", false)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	before, err := pinned.read(fullName, 0644)
	if err != nil {
		t.Fatal(err)
	}
	atSwitch := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	s.checkpoint = func(stage string) error {
		if stage == "exchange" {
			close(atSwitch)
			<-release
		}
		return nil
	}
	op := operation(t, s, id)
	go func() { _, e := s.Publish(t.Context(), op, "acme", next); done <- e }()
	select {
	case err := <-done:
		t.Fatalf("swap failed %v", err)
	case <-atSwitch:
	}
	pinnedKey, e1 := pinned.read(keyName, 0600)
	nextKey, e2 := os.ReadFile(s.Paths("example.com").PrivateKey)
	close(release)
	if err = <-done; err != nil || e1 != nil || e2 != nil {
		t.Fatalf("reader: %v %v %v", err, e1, e2)
	}
	if _, err = tls.X509KeyPair(before, pinnedKey); err != nil {
		t.Fatal("pinned key mismatch")
	}
	if _, err = tls.X509KeyPair(before, nextKey); err == nil {
		t.Fatal("accepted mixed-generation key")
	}
	if _, err = os.Stat(s.Paths("example.com").Directory); err != nil {
		t.Fatal("consumer affected publication")
	}
	dir := filepath.Join(s.data, "indirect")
	if err = os.Symlink(s.data, dir); err != nil {
		t.Fatal(err)
	}
	if err = New(s.db, dir).Initialize(); err == nil {
		t.Fatal("followed data symlink")
	}
	child := filepath.Join(s.data, "cert", "new")
	if err = os.Symlink("example.com", child); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Inspect(t.Context(), "", "new"); err == nil {
		t.Fatal("followed child symlink")
	}
}
