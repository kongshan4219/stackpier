//go:build linux

package server

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecursiveStampChangesOnNestedEdit(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "deep")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(sub, "file\n名字")
	if err := os.WriteFile(name, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	stamp := func() string {
		t.Helper()
		c := exec.Command("sh", "-c", treeStampScript, "sh", root)
		var stderr bytes.Buffer
		c.Stderr = &stderr
		b, e := c.Output()
		if e != nil || !strings.Contains(stderr.String(), "stackpier-find-ok") || !strings.Contains(stderr.String(), "stackpier-sort-ok") {
			t.Fatalf("stamp: %v %s", e, stderr.String())
		}
		return string(b)
	}
	before := stamp()
	if stamp() != before {
		t.Fatal("unstable unchanged tree")
	}
	st, _ := os.Stat(root)
	if err := os.WriteFile(name, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(root)
	if !st.ModTime().Equal(after.ModTime()) {
		t.Fatal("fixture changed top directory")
	}
	if stamp() == before {
		t.Fatal("nested modification failed to invalidate preview")
	}
	if err := os.WriteFile(filepath.Join(sub, "new"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if stamp() == before {
		t.Fatal("nested addition not bound")
	}
}
