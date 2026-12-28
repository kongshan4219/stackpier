package server_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/kongshan4219/stackpier/internal/server"
)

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
