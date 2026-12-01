package monitor

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/kongshan4219/stackpier/internal/server"
)

// Run executes the 7x24 background monitoring scheduler and expired-sample cleanup loop until
// ctx is canceled. On cancellation it stops dispatching new collections and waits for all
// in-flight server collections to finish before returning.
func (s *Service) Run(ctx context.Context) {
	if s == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}

	tickInterval := s.opts.TickInterval
	if tickInterval <= 0 {
		tickInterval = DefaultTickInterval
	}
	cleanupInterval := s.opts.CleanupInterval
	if cleanupInterval <= 0 {
		cleanupInterval = DefaultCleanupInterval
	}

	collectTicker := time.NewTicker(tickInterval)
	defer collectTicker.Stop()

	cleanupTicker := time.NewTicker(cleanupInterval)
	defer cleanupTicker.Stop()

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		select {
		case <-ctx.Done():
			return
		case <-collectTicker.C:
			if ctx.Err() != nil {
				return
			}
			s.dispatchDue(ctx, &wg)
		case <-cleanupTicker.C:
			if ctx.Err() != nil {
				return
			}
			s.runCleanup(ctx)
		}
	}
}

func (s *Service) dispatchDue(ctx context.Context, wg *sync.WaitGroup) {
	if ctx.Err() != nil || s.servers == nil || s.repo == nil || s.exec == nil {
		return
	}

	listCtx, listCancel := context.WithTimeout(ctx, dbWriteTimeout)
	servers, err := s.servers.List(listCtx)
	listCancel()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.opts.Logger.Warn("failed to list servers for scheduled metric collection",
			slog.String("reason", err.Error()),
		)
		return
	}

	type dueWork struct {
		srv     server.Server
		ep      serverEndpoint
		prevCPU *CPUSnapshot
		prevNet *NetSnapshot
	}

	now := s.now()
	enabledIDs := make(map[string]struct{}, len(servers))
	due := make([]dueWork, 0, len(servers))

	s.mu.Lock()
	for _, srv := range servers {
		if !srv.MonitorEnabled {
			continue
		}
		enabledIDs[srv.ID] = struct{}{}

		ep := serverEndpoint{host: srv.Host, port: srv.Port}
		st, exists := s.states[srv.ID]
		if !exists || st.endpoint != ep {
			st = &serverState{endpoint: ep}
			s.states[srv.ID] = st
		}

		if _, busy := s.inFlight[srv.ID]; busy {
			continue
		}
		if !st.nextRunAt.IsZero() && now.Before(st.nextRunAt) {
			continue
		}

		var prevCPU *CPUSnapshot
		if st.prevCPU != nil {
			c := *st.prevCPU
			prevCPU = &c
		}
		var prevNet *NetSnapshot
		if st.prevNet != nil {
			n := *st.prevNet
			prevNet = &n
		}

		s.inFlight[srv.ID] = struct{}{}
		due = append(due, dueWork{
			srv:     srv,
			ep:      ep,
			prevCPU: prevCPU,
			prevNet: prevNet,
		})
	}

	// Evict in-memory snapshots/backoff state for servers that were deleted or disabled
	// so re-enabling later never computes deltas against stale snapshots.
	for id := range s.states {
		if _, active := enabledIDs[id]; !active {
			delete(s.states, id)
		}
	}
	s.mu.Unlock()

	for _, work := range due {
		if ctx.Err() != nil {
			s.releaseInFlight(work.srv.ID)
			continue
		}
		wg.Add(1)
		go func(w dueWork) {
			defer wg.Done()
			defer s.releaseInFlight(w.srv.ID)
			_ = s.collectOnce(ctx, w.srv, w.ep, w.prevCPU, w.prevNet)
		}(work)
	}
}

func (s *Service) runCleanup(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if _, err := s.PurgeExpired(ctx); err != nil && ctx.Err() == nil {
		s.opts.Logger.Warn("failed to purge expired metric samples",
			slog.String("reason", err.Error()),
		)
	}
}

func (s *Service) releaseInFlight(serverID string) {
	s.mu.Lock()
	delete(s.inFlight, serverID)
	s.mu.Unlock()
}
