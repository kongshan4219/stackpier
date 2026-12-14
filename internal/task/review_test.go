package task

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kongshan4219/stackpier/internal/store"
)

func TestOutputReviewBoundaries(t *testing.T) {
	if got := RedactString("abcdef", "abcde", "cdef"); got != RedactedPlaceholder {
		t.Errorf("offline overlap = %q", got)
	}
	b := NewOutputBuffer(64, "abcde", "cdef")
	for _, c := range []byte("abcdef") {
		b.Write([]byte{c})
	}
	b.Flush()
	if got := b.String(); got != RedactedPlaceholder {
		t.Errorf("stream overlap = %q", got)
	}
	for _, afterWrite := range []bool{false, true} {
		b := NewOutputBuffer(64)
		if afterWrite {
			b.Write([]byte("ab"))
		} else {
			b.AddSecrets("other")
		}
		if err := b.AddSecrets("abcdef"); !errors.Is(err, errSecretRegistration) {
			t.Fatalf("invalid registration returned %v", err)
		}
		if n, err := b.Write([]byte("cdef")); n != 0 || err == nil {
			t.Errorf("write after invalid registration = %d, %v", n, err)
		}
	}
	for limit := 1; limit <= 6; limit++ {
		b := NewOutputBuffer(limit)
		for _, c := range []byte("你好\xff\xe5") {
			b.Write([]byte{c})
			if got := b.Snapshot(); !utf8.ValidString(got) || len(got) > limit {
				t.Fatalf("snapshot (%d) = %q", limit, got)
			}
		}
		b.Flush()
		if got := b.String(); !utf8.ValidString(got) || len(got) > limit {
			t.Fatalf("final = %q", got)
		}
	}
}

func TestSnapshotInvalidUTF8DoesNotJoinSecret(t *testing.T) {
	const secret = "abcdef"
	for limit := 1; limit <= 12; limit++ {
		b := NewOutputBuffer(limit, secret)
		check := func() {
			t.Helper()
			got := b.Snapshot()
			if strings.Contains(got, secret) || !utf8.ValidString(got) || len(got) > limit {
				t.Errorf("limit %d: unsafe snapshot %q", limit, got)
			}
		}
		for _, chunk := range []string{"界abc", "\xff", "def"} {
			b.Write([]byte(chunk))
			check()
		}
		b.Flush()
		check()
		if limit >= 3 && !strings.HasSuffix(b.String(), "def") {
			t.Errorf("limit %d: missing valid tail in %q", limit, b.String())
		}
	}
}

func TestCompletionRecovery(t *testing.T) {
	for _, mode := range []string{"panic", "deadline", "permanent", "connection", "terminal", "busy", "reject-success", "ignore-success", "superseded", "retry-fallback"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "complete.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			_, err = db.Exec(`CREATE TABLE tasks(id,status,output,error_code,error_message,sync_failure_stage,finished_at); INSERT INTO tasks(id,status) VALUES ('t','running'); CREATE TABLE task_executions(task_id,input_json,artifact_id); INSERT INTO task_executions VALUES ('t','private','artifact'); CREATE TABLE effects(value);`)
			if err != nil {
				t.Fatal(err)
			}
			s := NewService(db, nil)
			calls := 0
			want := StatusSucceeded
			wantEffects, wantCalls, wantInputs := 1, 1, 0
			var lock *sql.Tx
			if mode == "connection" {
				conn, err := db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				timer := time.AfterFunc(completionTxTimeout+200*time.Millisecond, func() { conn.Close() })
				defer timer.Stop()
			} else if mode == "busy" {
				db.SetMaxOpenConns(2)
				lock, err = db.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Rollback()
				if _, err := lock.Exec(`INSERT INTO effects VALUES (0)`); err != nil {
					t.Fatal(err)
				}
				wantCalls = 2
			} else if mode == "superseded" {
				// Recovery released this claim; the old callback must not run.
				if _, err := db.Exec(`UPDATE tasks SET status='failed'; DELETE FROM task_executions;
					INSERT INTO tasks(id,status) VALUES ('next','running'); INSERT INTO task_executions VALUES ('next','new','artifact')`); err != nil {
					t.Fatal(err)
				}
				want, wantEffects, wantCalls, wantInputs = StatusFailed, 0, 0, 1
			} else if mode == "reject-success" || mode == "ignore-success" {
				reject := `RAISE(ABORT, 'success rejected')`
				if mode == "ignore-success" {
					reject = `RAISE(IGNORE)`
				}
				if _, err := db.Exec(`CREATE TRIGGER reject_success BEFORE UPDATE OF status ON tasks WHEN NEW.status='succeeded' BEGIN SELECT ` + reject + `; END`); err != nil {
					t.Fatal(err)
				}
				want, wantEffects, wantCalls = StatusFailed, 0, 2
			} else if mode == "terminal" {
				wantCalls = 2
			} else {
				want, wantEffects = StatusFailed, 0
			}
			callback := func(ctx context.Context, tx *sql.Tx) error {
				calls++
				if _, err := tx.ExecContext(ctx, `INSERT INTO effects VALUES (1)`); err != nil {
					if lock != nil {
						lock.Rollback()
					}
					return err
				}
				switch mode {
				case "panic":
					panic("callback failed")
				case "permanent", "retry-fallback":
					return errors.New("business failure")
				case "deadline":
					<-ctx.Done()
					return ctx.Err()
				case "terminal":
					if calls == 1 {
						_, err := tx.Exec(`CREATE TEMP TRIGGER fail_update BEFORE UPDATE ON tasks BEGIN SELECT RAISE(ABORT, 'terminal write failed'); END`)
						return err
					}
				}
				return nil
			}
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("completion panic escaped: %v", p)
				}
			}()
			result := ExecutionResult{OnCompleteTx: callback}
			finishes := 0
			if mode == "retry-fallback" || mode == "terminal" || mode == "superseded" {
				result.FinalizeExternal = func(ctx context.Context, committed bool) error {
					finishes++
					// One connection: a finalizer inside a replayable tx would block.
					var status string
					if err := db.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id='t'`).Scan(&status); err != nil {
						return err
					}
					if mode == "terminal" && (!committed || status != StatusSucceeded) || mode == "retry-fallback" && (committed || status != StatusRunning) {
						t.Errorf("external finalizer committed=%t, task=%s", committed, status)
					}
					return nil
				}
			}
			if mode == "retry-fallback" {
				wantEffects = 1
				attempt := 0
				result.OnCompletionFailureTx = func(ctx context.Context, tx *sql.Tx) error {
					attempt++
					if _, err := tx.ExecContext(ctx, `INSERT INTO effects VALUES (2)`); err != nil {
						return err
					}
					switch attempt {
					case 1:
						return errors.New("fallback callback rejected")
					case 2:
						// Abort the failed terminal write, rolling back both the effect and trigger.
						_, err := tx.ExecContext(ctx, `CREATE TEMP TRIGGER reject_fallback BEFORE UPDATE ON tasks BEGIN SELECT RAISE(ABORT, 'failed write rejected'); END`)
						return err
					}
					return nil
				}
			}
			if err := s.completeTask("t", StatusSucceeded, "ok", "", "", result, nil); err != nil {
				t.Fatal(err)
			}
			if wantFinish := mode == "retry-fallback" || mode == "terminal"; wantFinish && finishes != 1 || !wantFinish && finishes != 0 {
				t.Errorf("external finalizer calls=%d", finishes)
			}
			var status string
			var inputs, effects int
			if err := db.QueryRow(`SELECT status,(SELECT count(*) FROM task_executions),(SELECT count(*) FROM effects) FROM tasks WHERE id='t'`).Scan(&status, &inputs, &effects); err != nil {
				t.Fatal(err)
			}
			if mode == "retry-fallback" {
				var effect int
				var message string
				if err := db.QueryRow(`SELECT value,error_message FROM effects,tasks`).Scan(&effect, &message); err != nil || effect != 2 || message != "business failure" {
					t.Errorf("committed effect=%d error_message=%q err=%v", effect, message, err)
				}
			}
			if status != want || inputs != wantInputs || effects != wantEffects || calls != wantCalls {
				t.Fatalf("status=%s inputs=%d effects=%d calls=%d", status, inputs, effects, calls)
			}
		})
	}
}

func TestClaimWaitingForConnection(t *testing.T) {
	for _, op := range []string{"pause", "stop"} {
		t.Run(op, func(t *testing.T) {
			db, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			conn, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			s := NewService(db, nil, WithMaxConcurrency(1))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := s.Start(ctx); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Second)
			for db.Stats().WaitCount == 0 {
				if time.Now().After(deadline) {
					t.Fatal("worker did not request connection")
				}
				runtime.Gosched()
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				if op == "pause" {
					s.Pause()
				} else {
					s.Stop(context.Background())
				}
			}()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Errorf("%s waited for connection", op)
			}
			cancel()
			conn.Close()
			<-done
			s.Stop(context.Background())
		})
	}
}

func TestConcurrentStopKeepsRestartedPoolActive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db, err := store.OpenM5Fixture(ctx, filepath.Join(t.TempDir(), "task.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	started := make(chan context.Context, 1)
	finish := make(chan struct{})
	s := NewService(db, RunnerFunc(func(run context.Context, _ *Execution) (ExecutionResult, error) {
		started <- run
		select {
		case <-finish:
		case <-run.Done():
		}
		return ExecutionResult{}, run.Err()
	}), WithMaxConcurrency(1))
	oldGate := make(chan struct{})
	s.SetClaimGate(func(claim context.Context) error {
		close(oldGate)
		<-claim.Done()
		return claim.Err()
	})
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-oldGate
	// Delay only the old Stop's exit notification. The worker can retire
	// normally and Start can publish the successor before the deadline wins.
	s.lifeMu.Lock()
	old := s.pool
	waitingPool := *old
	waitingPool.done = make(chan struct{})
	releaseStop := make(chan struct{}, 1)
	defer close(releaseStop)
	waitingPool.stopClaim = func() {
		old.stopClaim()
		<-releaseStop
	}
	waitingPool.stopRun = func(cause error) {
		old.stopRun(cause)
		close(waitingPool.done)
	}
	s.pool = &waitingPool
	s.lifeMu.Unlock()
	deadline, expire := context.WithDeadline(ctx, time.Now())
	defer expire()
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(deadline) }()
	<-old.done
	claimStarted := make(chan context.Context, 1)
	s.SetClaimGate(func(claim context.Context) error {
		select {
		case claimStarted <- claim:
		default:
		}
		return nil
	})
	_, err = db.ExecContext(ctx, `INSERT INTO servers(id,name,host,port,username,auth_type,ssh_secret,created_at,updated_at) VALUES ('s','server','host',22,'user','password','secret','now','now');
		INSERT INTO tasks(id,server_id,action,status,created_at) VALUES ('t','s','start','pending','now');
		INSERT INTO task_executions(task_id,workload_id,input_json,created_at) VALUES ('t','w','{}','now')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(ctx)
	var run context.Context
	select {
	case run = <-started:
	case <-ctx.Done():
		t.Fatal("new runner did not start")
	}
	claim := <-claimStarted
	releaseStop <- struct{}{}
	select {
	case err := <-stopped:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("old Stop returned %v", err)
		}
	case <-ctx.Done():
		t.Fatal("old Stop did not finish its timeout branch")
	}
	if claim.Err() != nil || run.Err() != nil {
		t.Errorf("new pool after old timeout: claim=%v run=%v", claim.Err(), run.Err())
	}
	close(finish)
	s.Stop(ctx)
	var status string
	if err := db.QueryRowContext(ctx, `SELECT status FROM tasks WHERE id='t'`).Scan(&status); err != nil || status != StatusSucceeded {
		t.Fatalf("new task status=%q err=%v", status, err)
	}
}

func TestGateErrorBackoff(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewService(db, nil, WithMaxConcurrency(1), WithPollInterval(time.Hour))
	calls := make(chan struct{}, 3)
	s.SetClaimGate(func(ctx context.Context) error {
		select {
		case calls <- struct{}{}:
		case <-ctx.Done():
		}
		return errors.New("gate closed")
	})
	s.Start(context.Background())
	defer s.Stop(context.Background())
	<-calls
	select {
	case <-calls:
		t.Fatal("gate immediately retried")
	case <-time.After(50 * time.Millisecond):
	}
}
