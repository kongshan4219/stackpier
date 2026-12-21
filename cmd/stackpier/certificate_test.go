package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCertificateStorageDisjoint(t *testing.T) {
	for _, field := range []string{"artifact_dir", "db_path"} {
		t.Run(field, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if e := os.WriteFile(path, []byte(fmt.Sprintf(`{"master_key":"fixture","listen_addr":"127.0.0.1:0","%s":"data/cert/nested"}`, field)), 0600); e != nil {
				t.Fatal(e)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			err := run(ctx, runOptions{configPath: path}, slog.New(slog.DiscardHandler))
			if err == nil || !strings.Contains(err.Error(), "certificate storage") {
				t.Fatalf("%s overlap: %v", field, err)
			}
			if _, e := os.Stat(filepath.Join(filepath.Dir(path), "data", "cert")); !os.IsNotExist(e) {
				t.Fatalf("unexpected writes %v", e)
			}
		})
	}
}

func TestCertificateSettingsReplayAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"listen_addr":"127.0.0.1:0","master_key":"fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Parallel PUTs can leave unused connections in StateNew until shutdown.
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	key := uuid.NewString()
	for boot := 0; boot < 2; boot++ {
		ctx, cancel := context.WithCancel(t.Context())
		addr, exit := startRunForTest(t, ctx, runOptions{configPath: path}, slog.New(slog.DiscardHandler))
		base := "http://" + addr + "/api/v1/"
		endpoint := base + "certificate-settings"
		if status, _, _ := doHTTPRequest(t, client, "GET", endpoint, ""); status != 401 {
			t.Fatalf("unauthenticated %d", status)
		}
		status, _, body := doHTTPRequest(t, client, "GET", endpoint, "fixture")
		if status != 200 || !strings.Contains(string(body), fmt.Sprintf(`"revision":%d`, boot+1)) {
			cancel()
			t.Fatalf("settings on boot %d: %d %s", boot, status, body)
		}
		put := func(at string) string {
			req, _ := http.NewRequest("PUT", endpoint, strings.NewReader(fmt.Sprintf(`{"check_time":"%s","revision":1,"webhook_ids":[]}`, at)))
			req.Header.Set("Authorization", "Bearer fixture")
			req.Header.Set("Idempotency-Key", key)
			resp, err := client.Do(req)
			if err != nil {
				return err.Error()
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			return fmt.Sprintf("%d %s %s", resp.StatusCode, resp.Header.Get("Cache-Control"), b)
		}
		replies := make(chan string, 6)
		for range cap(replies) {
			go func() { replies <- put("23:59") }()
		}
		for range cap(replies) {
			if v := <-replies; !strings.HasPrefix(v, "200 no-store") || !strings.Contains(v, `"revision":2`) {
				cancel()
				t.Fatal(v)
			}
		}
		if v := put("10:00"); !strings.HasPrefix(v, "409 ") {
			cancel()
			t.Fatal(v)
		}
		for k, want := range map[string]string{key: `"status":200`, uuid.NewString(): `"status":0`} {
			st, _, b := doHTTPRequest(t, client, "GET", base+"certificate-requests/"+k, "fixture")
			if st != 200 || !strings.Contains(string(b), want) {
				cancel()
				t.Fatalf("request lookup %d %s", st, b)
			}
		}
		client.CloseIdleConnections()
		cancel()
		if err := waitRunExit(t, exit); err != nil {
			t.Fatal(err)
		}
	}
}
