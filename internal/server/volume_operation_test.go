package server_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/workload"
	"github.com/kongshan4219/stackpier/internal/workload/driver"
)

type volumeOperations struct {
	db       *sql.DB
	repo     *server.Repository
	svc      *server.Service
	ops      *workload.Operations
	serverID string
}

func newVolumeOperations(t *testing.T, exec remote.Executor) volumeOperations {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`PRAGMA foreign_keys=ON; CREATE TEMP TABLE stackpier_writer_011(marker INTEGER); CREATE TEMP TABLE stackpier_writer_012(marker INTEGER)`); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("../store/migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(b)); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	repo := server.NewRepository(db)
	svc := server.NewService(repo, exec, 30, 10, nil)
	s, err := svc.Create(t.Context(), server.CreateInput{Name: "s", Host: "old.example", Username: "user", AuthType: "password", SSHSecret: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO docker_volumes(id,server_id,endpoint,engine_id,name,first_seen_at,last_seen_at,state,state_at) VALUES('volume',?,'unix:///run/docker.sock','fixture','data','','','unknown','')`, s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO docker_volume_roles SELECT server_id,endpoint,engine_id,name,'managed' FROM docker_volumes`); err != nil {
		t.Fatal(err)
	}
	ops := workload.NewOperations(workload.NewService(db, nil), nil, repo, nil, driver.NewDockerComposeDriver(exec, nil), config.Config{})
	return volumeOperations{db, repo, svc, ops, s.ID}
}

type volumeEngine struct {
	*mockExecutor
	afterDelete func()
}

func volumeExecutor(host string, afterDelete func()) *volumeEngine {
	return &volumeEngine{&mockExecutor{execFn: func(ctx context.Context, target remote.Target, cmd string) (remote.CommandResult, error) {
		if target.Host != host {
			return remote.CommandResult{}, fmt.Errorf("unexpected host %s, want %s", target.Host, host)
		}
		var out string
		switch {
		case strings.Contains(cmd, "probe_client DIRECT"):
			out = "UID=0\nDIRECT_COMPOSE=true\nDIRECT_INFO=ok\nDIRECT_ENDPOINT=unix:///run/docker.sock\nDIRECT_ENGINE=fixture\n"
		case strings.HasSuffix(cmd, "docker container ls -aq --no-trunc"):
		case strings.Contains(cmd, "docker volume inspect --format"):
			out = "data\n"
		default:
			return remote.CommandResult{}, fmt.Errorf("unexpected command: %s", cmd)
		}
		return remote.CommandResult{Stdout: out}, nil
	}}, afterDelete}
}

func (e *volumeEngine) ExecDuplex(ctx context.Context, target remote.Target, cmd string, exchange func(io.ReadWriter) error) error {
	const info = `{"ID":"fixture"}`
	stream := struct {
		io.Reader
		io.Writer
	}{
		io.MultiReader(strings.NewReader(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(info), info)), strings.NewReader("HTTP/1.1 204 No Content\r\n\r\n")), io.Discard,
	}
	if err := exchange(stream); err != nil {
		return err
	}
	if e.afterDelete != nil {
		e.afterDelete()
	}
	return nil
}

func asyncOperation(fn func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	return done
}

func TestServerOperationAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repo := server.NewRepository(nil) // admission never needs a SQLite connection
		hold, err := repo.AcquireOperation(t.Context(), "a")
		if err != nil {
			t.Fatal(err)
		}
		other, err := repo.AcquireOperation(t.Context(), "b")
		if err != nil {
			t.Fatalf("unrelated server blocked: %v", err)
		}
		other()
		if _, err := repo.AcquireOperation(t.Context(), "a"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("wait without caller deadline: %v", err)
		}
		hold()
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := repo.AcquireOperation(canceled, "a"); !errors.Is(err, context.Canceled) {
			t.Fatalf("already canceled: %v", err)
		}
		release, err := repo.AcquireOperation(t.Context(), "a")
		if err != nil {
			t.Fatalf("waiter leaked ownership: %v", err)
		}
		release()
	})
}

func TestQueuedVolumeOperationReadsCommittedTarget(t *testing.T) {
	for _, op := range []string{"refresh", "delete"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				engine := volumeExecutor("new.example", nil)
				f := newVolumeOperations(t, engine)
				call := func(ctx context.Context) error {
					if op == "refresh" {
						_, err := f.ops.RefreshDockerVolumes(ctx, f.serverID)
						return err
					}
					_, err := f.ops.DeleteDockerVolume(ctx, f.serverID, "volume")
					return err
				}
				commit := make(chan struct{})
				release := sync.OnceFunc(func() { close(commit) })
				defer release()
				patch := asyncOperation(func() error {
					_, err := f.repo.UpdateInTx(t.Context(), f.serverID, func(s server.Server) (server.Server, bool, error) {
						<-commit
						s.Host = "new.example"
						return s, true, nil
					})
					return err
				})
				synctest.Wait() // mutation holds the only SQLite connection
				before := f.db.Stats().WaitCount
				ctx, cancel := context.WithCancel(t.Context())
				queued := asyncOperation(func() error { return call(ctx) })
				synctest.Wait()
				cancel()
				if err := <-queued; !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled waiter: %v", err)
				}
				volume := asyncOperation(func() error { return call(t.Context()) })
				synctest.Wait()
				if f.db.Stats().WaitCount != before {
					t.Error("volume request tried to read SQLite before acquiring server gate")
				}
				release()
				if err := <-patch; err != nil {
					t.Fatal(err)
				}
				if err := <-volume; err != nil {
					t.Fatal(err)
				}
				if engine.execCalls.Load() == 0 {
					t.Fatal("no Engine check at new target")
				}
			})
		})
	}
}

func TestServerMutationWaitsForVolumeDeleteReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rm := make(chan struct{})
		reply := make(chan struct{})
		ack := sync.OnceFunc(func() { close(reply) })
		defer ack()
		f := newVolumeOperations(t, volumeExecutor("old.example", func() { close(rm); <-reply }))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		volume := asyncOperation(func() error { _, err := f.ops.DeleteDockerVolume(ctx, f.serverID, "volume"); return err })
		select {
		case <-rm:
		case err := <-volume:
			t.Fatalf("did not reach rm: %v", err)
		}
		if _, err := f.svc.Get(t.Context(), f.serverID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.ops.ListDockerVolumes(t.Context(), f.serverID); err != nil {
			t.Fatal(err)
		}
		deadline, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		if err := f.svc.Delete(deadline, f.serverID); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("server delete during rm: %v", err)
		}

		// HTTP cancellation cannot retract the command. Reserve the only SQLite
		// connection to stop its independent receipt writer after the reply.
		conn, err := f.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		cancel()
		before := f.db.Stats().WaitCount
		ack()
		synctest.Wait()
		if f.db.Stats().WaitCount != before+1 {
			t.Fatal("receipt writer did not queue for SQLite")
		}
		patch := asyncOperation(func() error {
			_, err := f.svc.Patch(t.Context(), f.serverID, server.PatchInput{Host: strPtr("new.example")})
			return err
		})
		synctest.Wait()
		if f.db.Stats().WaitCount != before+1 {
			t.Fatal("patch reached SQLite before receipt completed")
		}
		conn.Close()
		if err := <-volume; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled volume request: %v", err)
		}
		if err := <-patch; err != nil {
			t.Fatal(err)
		}
		var host, receipt string
		if err := f.db.QueryRow(`SELECT s.host,d.result FROM servers s JOIN docker_volumes v ON v.server_id=s.id JOIN docker_volume_delete_results d ON d.volume_id=v.id WHERE s.id=?`, f.serverID).Scan(&host, &receipt); err != nil || host != "new.example" || receipt != "deleted" {
			t.Fatalf("host=%s receipt=%s err=%v", host, receipt, err)
		}
	})
}
