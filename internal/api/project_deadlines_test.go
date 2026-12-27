package api_test

import (
	"context"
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
	site     driver.Site
	stall    string
	transfer time.Duration
	deadline map[string]time.Time
	attempts map[string]int
	wait     int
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
	if script == "docker compose version --short" {
		return remote.CommandResult{Stdout: "2.29.0\n"}, nil
	}
	if strings.HasPrefix(script, "docker compose ") {
		args := extractQuotedArgs(strings.TrimPrefix(script, "docker compose "))
		contains := func(want string) bool {
			for _, a := range args {
				if a == want {
					return true
				}
			}
			return false
		}
		if contains("ps") {
			return remote.CommandResult{Stdout: "[]\n"}, nil
		}
		if contains("up") {
			if h.deadline != nil {
				h.deadline["publish"], _ = ctx.Deadline()
			}
			if h.attempts != nil {
				h.attempts["publish"]++
			}
			h.wait = 0
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "--wait-timeout" {
					for _, ch := range args[i+1] {
						if ch >= '0' && ch <= '9' {
							h.wait = h.wait*10 + int(ch-'0')
						}
					}
				}
			}
			return remote.CommandResult{ExitCode: 1, Stderr: "compose failed"}, nil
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

func TestM6ProjectDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name, kind, desired                  string
		deploy, wait, transfer, limit, extra int
	}{
		{"near default deadline", "docker_compose", "running", 0, 0, 1790, 1800, 120},
		{"custom", "docker_compose", "running", 60, 4, 59, 60, 4},
		{"stopped", "docker_compose", "stopped", 60, 4, 59, 60, 0},
		{"binary", "binary", "running", 60, 4, 59, 60, 0},
		{"transfer timeout", "docker_compose", "running", 60, 30, 61, 60, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host := &deadlineHost{
					deadline: map[string]time.Time{}, attempts: map[string]int{},
					transfer: time.Duration(tc.transfer) * time.Second,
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
				time.Sleep(time.Duration(tc.transfer+1) * time.Second)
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
				if tc.transfer > tc.limit {
					if task["error_code"] != "SSH_TIMEOUT" || task["sync_failure_stage"] != "prepare" || host.attempts["publish"] != 0 {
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
