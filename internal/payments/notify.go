package payments

import (
	"context"
	"net/http"
	"sync"
)

// Delivery may outlive a payment request but cannot outlive its handler.
type notifier struct {
	url     string
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	pending sync.WaitGroup
}

func (n *notifier) dispatch(id, trace string) {
	if n.url == "" {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ctx.Err() != nil {
		return
	}
	n.pending.Go(func() {
		// A failed notification must never repeat or roll back a charge.
		body := map[string]string{"paymentId": id}
		_, _ = call(n.ctx, http.MethodPost, n.url, trace, defaultTimeout, body, nil)
	})
}

// Close stops workers, prevents further dispatch and drains notifications.
func (s *Handler) Close() {
	if s.refunds != nil {
		s.refunds.stop()
	}
	s.StopStreams()
	s.StopReports()
	n := &s.notifications
	if n.url == "" {
		return
	}
	n.mu.Lock()
	n.cancel()
	n.mu.Unlock()
	n.pending.Wait()
}
