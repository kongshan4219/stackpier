package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

type summaryTestStream struct {
	io.Reader
	io.Writer
}

type summaryTestReadFunc func([]byte) (int, error)

func (f summaryTestReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestWalkBoundSummariesVisitsBeforeReadingNextRow(t *testing.T) {
	const chunked = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n"
	first := `[{"Id":"` + inventoryID + `","Labels":{"com.docker.compose.project":"blog"},"Mounts":[{"Type":"volume","Name":"v","Source":"/src","Destination":"/dst","RW":false}]}`
	last := `,{"Id":"` + strings.Repeat("b", 64) + `","Mounts":[]}]` + "\n"
	chunk := func(s string) string { return fmt.Sprintf("%x\r\n%s\r\n", len(s), s) }
	tail := strings.NewReader(chunk(last) + "0\r\n\r\n")
	visited := 0
	r := io.MultiReader(strings.NewReader(chunked+chunk(first)), summaryTestReadFunc(func(p []byte) (int, error) {
		if visited == 0 {
			t.Fatal("read second chunk before visiting complete first row")
		}
		return tail.Read(p)
	}))
	var request strings.Builder
	err := walkBoundContainerSummaries(t.Context(), summaryTestStream{r, &request}, "/v1.48", func(c boundContainerSummary) error {
		if visited == 0 {
			if c.ID != inventoryID || c.Labels["com.docker.compose.project"] != "blog" || len(c.Mounts) != 1 {
				t.Fatal("missing summary fields")
			}
			m := c.Mounts[0]
			if m.Type != "volume" || m.Source != "/src" || m.Name != "v" || m.Destination != "/dst" || m.RW == nil || *m.RW {
				t.Fatal("missing mount fields")
			}
		} else if c.Labels != nil || len(c.Mounts) != 0 {
			t.Fatal("stale fields from previous row")
		}
		visited++
		return nil
	})
	if err != nil || visited != 2 {
		t.Fatalf("visited=%d err=%v", visited, err)
	}
	if !strings.HasPrefix(request.String(), "GET /v1.48/containers/json?all=1 HTTP/1.1\r\n") {
		t.Fatalf("wrong versioned request: %s", request.String())
	}
}

func TestWalkBoundSummariesRequiresCompleteFraming(t *testing.T) {
	for name, response := range map[string]string{
		"short content length":      "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\n[]",
		"short chunked body":        "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\n[]\r\n",
		"short trailer":             "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\n[]\r\n0\r\n",
		"unsolicited buffered data": wireReply(200, `[]`) + "PRIVATE",
		"nonpersistent":             "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n[]",
		"bad status":                wireReply(500, `[]`),
		"oversized headers":         "HTTP/1.1 200 OK\r\nX-Pad: " + strings.Repeat("x", 64<<10) + "\r\nContent-Length: 2\r\n\r\n[]",
	} {
		t.Run(name, func(t *testing.T) {
			err := walkBoundContainerSummaries(t.Context(), summaryTestStream{strings.NewReader(response), io.Discard}, localVolumeAPI, func(boundContainerSummary) error { t.Fatal("unexpected row"); return nil })
			if err == nil {
				t.Fatal("accepted incomplete or unusable response")
			}
			assertInventorySafeError(t, err)
		})
	}
}

func TestWalkBoundSummariesCancellation(t *testing.T) {
	t.Run("between buffered rows", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		body := `[{"Id":"` + inventoryID + `","Mounts":[]},{"Id":"` + strings.Repeat("b", 64) + `","Mounts":[]}]`
		visits := 0
		err := walkBoundContainerSummaries(ctx, summaryTestStream{strings.NewReader(wireReply(200, body)), io.Discard}, localVolumeAPI, func(boundContainerSummary) error { visits++; cancel(); return nil })
		if visits != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("visits=%d err=%v", visits, err)
		}
	})
	t.Run("waiting for end of body", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		r, w := io.Pipe()
		defer r.Close()
		// As required by ExecDuplex, the owner interrupts blocked pipe I/O.
		stop := context.AfterFunc(ctx, func() { w.CloseWithError(ctx.Err()) })
		defer stop()
		stream := io.MultiReader(strings.NewReader("HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\n[]"), r)
		err := walkBoundContainerSummaries(ctx, summaryTestStream{stream, io.Discard}, localVolumeAPI, nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestBoundLargeContainerSummaries(t *testing.T) {
	// Ordinary stopped containers with unrelated metadata, not container inspections.
	var b strings.Builder
	b.WriteByte('[')
	label := strings.Repeat("x", 8<<10)
	for i := 0; i < 512; i++ {
		fmt.Fprintf(&b, `{"Id":"%064x","Mounts":[],"Labels":{"example.note":"%s"}},`, i, label)
	}
	prefix := b.String()
	if len(prefix) <= 4<<20 {
		t.Fatal("fixture does not cross former response limit")
	}
	free := `{"Id":"` + inventoryID + `","Mounts":[]}]`
	busy := `{"Id":"` + inventoryID + `","Mounts":[` + volumeRow + `]}]`
	for _, tc := range []struct {
		name, tail, want string
		remove           bool
	}{
		{"free", free, "unused", false},
		{"delete free", free, "deleted", true},
		{"last container uses volume", busy, "in_use", true},
		{"bad tail after free", free + ` {}`, "unknown", true},
		{"bad tail after match", busy + ` !`, "unknown", true},
		{"truncated after match", strings.TrimSuffix(busy, "]"), "unknown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			duplex := &boundPipeFake{Executor: volumeProbeExec(t, inventoryProbe), replies: []string{wireReply(200, `{"ID":"fixture"}`), wireReply(200, prefix+tc.tail), wireReply(200, `{"Name":"abc123"}`), wireReply(204, "")}}
			d := NewDockerComposeDriver(duplex, nil)
			check := d.VolumeState
			if tc.remove {
				check = d.DeleteVolume
			}
			state, err := check(t.Context(), inventoryRef(), "abc123")
			requests := []string{"GET /v1.41/info", "GET /v1.41/containers/json?all=1"}
			if tc.want != "unknown" {
				requests = append(requests, "GET /v1.41/volumes/abc123")
			}
			if tc.want == "deleted" {
				requests = append(requests, "DELETE /v1.41/volumes/abc123")
			}
			if state != tc.want || (err != nil) != (state == "unknown" || state == "in_use") || !slices.Equal(duplex.requests, requests) {
				t.Fatalf("state=%s err=%v requests=%v", state, err, duplex.requests)
			}
			if state == "in_use" {
				assertVolumeConflict(t, err)
			}
		})
	}
}
