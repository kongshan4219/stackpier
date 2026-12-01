package task

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"runtime"
	"testing"
	"time"
	"unicode/utf8"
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

func TestCompletionRecovery(t *testing.T) {
	for _, mode := range []string{"panic", "deadline", "connection"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "complete.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			_, err = db.Exec(`CREATE TABLE tasks(id,status,output,error_code,error_message,finished_at); INSERT INTO tasks(id,status) VALUES ('t','running'); CREATE TABLE task_executions(task_id,input_json,artifact_id); INSERT INTO task_executions VALUES ('t','private','artifact'); CREATE TABLE effects(value);`)
			if err != nil {
				t.Fatal(err)
			}
			s := NewService(db, nil)
			var callback OnCompleteFunc
			want := StatusFailed
			if mode == "connection" {
				want = StatusSucceeded
				conn, err := db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				timer := time.AfterFunc(completionTxTimeout+200*time.Millisecond, func() { conn.Close() })
				defer timer.Stop()
			} else {
				callback = func(ctx context.Context, tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `INSERT INTO effects VALUES (1)`); err != nil {
						return err
					}
					if mode == "panic" {
						panic("callback failed")
					}
					<-ctx.Done()
					return ctx.Err()
				}
			}
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("completion panic escaped: %v", p)
				}
			}()
			if err := s.completeTask("t", StatusSucceeded, "ok", "", "", callback, nil); err != nil {
				t.Fatal(err)
			}
			var status string
			var inputs, effects int
			if err := db.QueryRow(`SELECT status,(SELECT count(*) FROM task_executions),(SELECT count(*) FROM effects) FROM tasks`).Scan(&status, &inputs, &effects); err != nil {
				t.Fatal(err)
			}
			if status != want || inputs != 0 || effects != 0 {
				t.Fatalf("status=%s inputs=%d effects=%d", status, inputs, effects)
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

// stopBarrier holds an old Stop in its wait select while the next generation starts.
type stopBarrier struct {
	context.Context
	waiting chan struct{}
	release chan struct{}
}

func (b *stopBarrier) Done() <-chan struct{} { close(b.waiting); <-b.release; return b.Context.Done() }

func TestConcurrentStopKeepsRestartedPoolActive(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewService(db, nil, WithMaxConcurrency(1))
	generation := make(chan context.Context, 1)
	s.SetClaimGate(func(ctx context.Context) error {
		select {
		case generation <- ctx:
		case <-ctx.Done():
		}
		<-ctx.Done()
		return ctx.Err()
	})
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := <-generation
	stopCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	barrier := &stopBarrier{stopCtx, make(chan struct{}), make(chan struct{})}
	done := make(chan struct{})
	go func() { defer close(done); s.Stop(barrier) }()
	<-barrier.waiting
	<-first.Done()
	// A second Stop joins the first generation before Start publishes its successor.
	s.Stop(context.Background())
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(context.Background())
	second := <-generation
	cancel()
	close(barrier.release)
	<-done
	if second.Err() != nil {
		t.Fatal("old Stop canceled the restarted pool")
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
