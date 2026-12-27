package server

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFilePlanBoundOnce(t *testing.T) {
	var operations fileOperations
	p, err := operations.add(filePlan{server: "s", request: FileRequest{Action: "save"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range [][2]string{{"bad", "upload"}, {"s", "commit"}} {
		if _, e := operations.begin(tc[0], p.OperationID, tc[1]); e == nil {
			t.Fatal("unexpected admission")
		}
	}
	var count atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if _, e := operations.begin("s", p.OperationID, "upload"); e == nil {
				count.Add(1)
			}
		})
	}
	wg.Wait()
	if count.Load() != 1 {
		t.Fatal(count.Load())
	}
	_, _ = (transferProgress{&operations, p.OperationID}).Write([]byte("abcd"))
	operations.finish(p, nil)
	got, err := operations.begin("s", p.OperationID, "result")
	if err != nil || got.Status != "completed" || got.Transferred != 4 {
		t.Fatal(got, err)
	}
	got.expires = time.Now().Add(-time.Minute)
	operations.items[got.OperationID] = got
	if _, err = operations.begin("s", p.OperationID, "upload"); err == nil {
		t.Fatal("accepted expired plan")
	}
}

func TestFileBoundary(t *testing.T) {
	for _, p := range []string{"", "a", "/a/../b", "//etc", "/a\x00b", "/a/."} {
		if validFilePath(p) {
			t.Fatal(p)
		}
	}
	if !validFilePath("/空 格/日志 '1'") || quoteFile("a'b") != "'a'\\''b'" {
		t.Fatal("literal names")
	}
	if validText(bytes.Repeat([]byte{'a'}, editLimit)) != nil {
		t.Fatal("limit")
	}
	for _, b := range [][]byte{{0}, {255}, bytes.Repeat([]byte{'a'}, editLimit+1)} {
		if validText(b) == nil {
			t.Fatal("expected invalid text")
		}
	}
	f := fileSession{srv: Server{ManagedRoot: "/site"}, owners: map[string]map[string]bool{"edge": {"conf": true}, "unknown": nil}}
	for p, want := range map[string]string{"/site/workloads/edge/project/conf/a": "模板", "/site/workloads/edge/project/html/a": "", "/site/workloads/edge/.env": "平台", "/site/workloads/unknown/project/data": "归属未知", "/etc/passwd": "系统", "/site/workloads/edge/state/version.json": "平台"} {
		if got := f.risk(p); got != want {
			t.Fatalf("%q got %q want %q", p, got, want)
		}
	}
}
