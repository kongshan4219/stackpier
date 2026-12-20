package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

// The worker, task database, SSH request encoding and deadlines are real.
// Only the transport advances virtual time and supplies remote observations.
type deadlineHost struct {
	binaryHost
	site             driver.Site
	stall            string
	transfer, images time.Duration
	deadline         map[string]time.Time
	attempts         map[string]int
	wait             int
}

func (h *deadlineHost) Exec(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
	script := strings.TrimSpace(extractShellScript(cmd))
	if script == "id -u" {
		if h.deadline != nil {
			h.deadline["inspect"], _ = ctx.Deadline()
		}
		if h.attempts != nil {
			h.attempts["inspect"]++
		}
		if h.stall == "inspect" {
			<-ctx.Done()
			return remote.CommandResult{}, &remote.TimeoutError{Err: ctx.Err()}
		}
	}
	if script == "systemctl daemon-reload" {
		if h.deadline != nil {
			h.deadline["publish"], _ = ctx.Deadline()
		}
		if h.attempts != nil {
			h.attempts["publish"]++
		}
	}
	return h.binaryHost.Exec(ctx, target, cmd)
}

func (h *deadlineHost) Upload(ctx context.Context, _ remote.Target, remotePath string, src io.Reader) error {
	if strings.Contains(remotePath, "stackpier-stage-") {
		h.deadline["transfer"], _ = ctx.Deadline()
		h.attempts["transfer"]++
		time.Sleep(h.transfer)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	fs := h.ensureFS()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.putFile(remotePath, data, 0o600)
}

type projectReply struct {
	bytes.Buffer
	request func(driver.ProjectCommand) (driver.Site, error)
}

func (p *projectReply) Write(data []byte) (int, error) {
	var cmd driver.ProjectCommand
	if err := json.Unmarshal(data, &cmd); err != nil {
		return 0, err
	}
	site, err := p.request(cmd)
	if err != nil {
		return 0, err
	}
	return len(data), json.NewEncoder(&p.Buffer).Encode(site)
}

func (h *deadlineHost) ExecDuplex(ctx context.Context, _ remote.Target, _ string, exchange func(io.ReadWriter) error) error {
	return exchange(&projectReply{request: func(c driver.ProjectCommand) (driver.Site, error) {
		h.deadline[c.Op], _ = ctx.Deadline()
		h.attempts[c.Op]++
		if h.stall == c.Op {
			<-ctx.Done()
			return driver.Site{}, &remote.TimeoutError{Err: ctx.Err()}
		}
		if c.Compose != nil && h.site.Compose == nil {
			h.site.Compose = &driver.ComposeSite{Engine: driver.ComposeEngine{Endpoint: "unix:///var/run/docker.sock", ID: "engine"}}
		}
		switch c.Op {
		case "images":
			time.Sleep(h.images)
			if ctx.Err() != nil {
				return driver.Site{}, ctx.Err()
			}
			h.site.Compose.Images = map[string]string{"web": "fixture"}
		case "establish":
			h.site.Exists = true
		case "sync":
			h.site.Manifest = c.Manifest
			h.site.Entries = c.Manifest.Entries
		case "publish":
			if c.Compose != nil {
				h.wait = c.Compose.Wait
				return driver.Site{Error: "compose_up"}, nil
			}
			h.site.Unit, h.site.Enabled, h.site.Release = "running", true, c.Release
			h.site.UnitSHA = fmt.Sprintf("%x", sha256.Sum256([]byte(c.Unit)))
			h.site.EnvSHA = fmt.Sprintf("%x", sha256.Sum256([]byte(c.Env)))
		}
		return h.site, nil
	}})
}

func TestM6ProjectDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name, kind, desired                          string
		deploy, wait, transfer, images, limit, extra int
	}{
		{"near default deadline", "docker_compose", "running", 0, 0, 900, 890, 1800, 120},
		{"custom", "docker_compose", "running", 60, 4, 11, 48, 60, 4},
		{"stopped", "docker_compose", "stopped", 60, 4, 11, 48, 60, 0},
		{"binary", "binary", "running", 60, 4, 59, 0, 60, 0},
		{"image timeout", "docker_compose", "running", 60, 30, 11, 50, 60, 0},
		{"transfer timeout", "docker_compose", "running", 60, 30, 61, 0, 60, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host := &deadlineHost{
					site: driver.Site{Unit: "absent"}, deadline: map[string]time.Time{}, attempts: map[string]int{},
					transfer: time.Duration(tc.transfer) * time.Second, images: time.Duration(tc.images) * time.Second,
				}
				// A single worker owns the clock. Idle queue polling must not
				// generate thousands of database reads during virtual waits.
				b := projectFixtureWithHost(t, host, config.Config{TaskMaxConcurrency: 1, DeployTimeoutSec: tc.deploy, ComposeWaitTimeoutSec: tc.wait})
				draft := binaryDraft
				if tc.kind == "docker_compose" {
					b.add("one", "services:\n  web:\n    image: busybox")
					draft = systemdDraft(tc.kind, "web", tc.desired, map[string]any{"compose_file": "bin/server"})
				}
				path := "workloads/" + b.call("POST", "workloads", draft, 201)["id"].(string)
				host.stall = "inspect"
				problem := b.call("POST", path+"/deploy-preview", "", 504)
				if problem["code"] != "SSH_TIMEOUT" || problem["deploy_token"] != nil {
					t.Fatal(problem)
				}
				var n int
				if err := b.db.QueryRow("SELECT count(*) FROM tasks").Scan(&n); err != nil || n != 0 {
					t.Fatal(n, err)
				}
				host.stall = ""
				preview := b.call("POST", path+"/deploy-preview", "", 200)
				token, ok := preview["deploy_token"].(string)
				if !ok {
					t.Fatal(preview)
				}
				id := b.call("POST", path+"/actions/deploy", `{"deploy_token":"`+token+`"}`, 202)["task_id"].(string)
				synctest.Wait()
				start := time.Now()
				time.Sleep(time.Duration(tc.transfer+tc.images+1) * time.Second)
				synctest.Wait()
				task := b.call("GET", "tasks/"+id, "", 200)
				status := "failed"
				controls := []string{"stop", "remove"}
				if tc.kind == "binary" {
					status = "succeeded"
					controls = []string{"start", "restart", "stop", "remove"}
				}
				if task["status"] != status || host.attempts["transfer"] != 1 {
					t.Fatal(task, host.attempts)
				}
				if !host.deadline["transfer"].Equal(start.Add(time.Duration(tc.limit) * time.Second)) {
					t.Fatal(start, host.deadline)
				}
				if host.attempts["images"] > 0 && (host.attempts["images"] != 1 || host.deadline["images"] != host.deadline["transfer"]) {
					t.Fatal(host.deadline)
				}
				if tc.transfer+tc.images > tc.limit {
					stage := "images"
					if tc.transfer > tc.limit {
						stage = "prepare"
					}
					if task["error_code"] != "SSH_TIMEOUT" || task["sync_failure_stage"] != stage || host.attempts["publish"] != 0 || host.site.Exists {
						t.Fatal(task, host.attempts)
					}
					return
				}
				if host.attempts["publish"] != 1 || host.wait != tc.extra || host.deadline["publish"].Sub(host.deadline["transfer"]) != time.Duration(tc.extra)*time.Second {
					t.Fatal(host.deadline, host.wait, task)
				}
				for _, action := range controls {
					body := ""
					if action == "remove" {
						body = `{"remove_mode":"full"}`
					}
					host.stall = "inspect"
					id = b.call("POST", path+"/actions/"+action, body, 202)["task_id"].(string)
					synctest.Wait()
					if left := time.Until(host.deadline["inspect"]); left != 5*time.Minute {
						t.Fatal(action, left)
					}
					time.Sleep(5 * time.Minute)
					synctest.Wait()
					if task = b.call("GET", "tasks/"+id, "", 200); task["error_code"] != "SSH_TIMEOUT" {
						t.Fatal(task)
					}
				}
			})
		})
	}
}
