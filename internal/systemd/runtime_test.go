package systemd

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestRefreshInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var count atomic.Int32
		go runRefresh(ctx, nil, func(context.Context) { count.Add(1) })
		synctest.Wait()
		time.Sleep(59 * time.Second)
		synctest.Wait()
		if n := count.Load(); n != 0 {
			t.Fatalf("early refresh: %d", n)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if n := count.Load(); n != 1 {
			t.Fatalf("refreshes at 60 seconds: %d", n)
		}
		cancel()
		synctest.Wait()
		time.Sleep(time.Minute)
		if count.Load() != 1 {
			t.Fatal("refresh after shutdown")
		}
	})
}
