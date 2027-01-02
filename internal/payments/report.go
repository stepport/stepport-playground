package payments

import (
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	maxReports     = 128
	maxPending     = 32
	reportDelay    = 150 * time.Millisecond
	reportDeadline = 6 * time.Second
	reportLifetime = 2 * time.Minute
)

type report struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Count  *int   `json:"count,omitempty"`
}

type reportJob struct {
	report   report
	expires  time.Time
	deadline time.Time
	release  chan struct{}
}

type reportRegistry struct {
	mu      sync.Mutex
	jobs    map[string]*reportJob
	active  int
	workers sync.WaitGroup
	stop    context.Context
	cancel  context.CancelFunc
	write   func(context.Context, report) error
}

func (s *Handler) registerReports(mux *http.ServeMux) {
	s.reports.jobs = make(map[string]*reportJob)
	s.reports.stop, s.reports.cancel = context.WithCancel(context.Background())
	mux.HandleFunc("POST /reports", s.protect(s.submitReport))
	mux.HandleFunc("GET /reports/{id}", s.protect(s.reports.status))
	mux.HandleFunc("PUT /reports/{id}", s.protect(s.reports.release))
}

// StopReports cancels held jobs and in-flight writes as graceful shutdown starts.
func (s *Handler) StopReports() {
	reg := &s.reports
	reg.mu.Lock()
	reg.cancel()
	clear(reg.jobs)
	reg.mu.Unlock()
	reg.workers.Wait()
}

func emptySignal(r *http.Request) bool {
	var one [1]byte
	_, err := io.ReadFull(r.Body, one[:])
	return err == io.EOF
}

func (s *Handler) submitReport(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	mode := "complete"
	if q.Has("mode") {
		mode = q.Get("mode")
	}
	if err != nil || len(q) > 1 || len(q) == 1 && len(q["mode"]) != 1 ||
		(mode != "complete" && mode != "fail" && mode != "hold") || !emptySignal(r) {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	// Take a read-only snapshot of the aggregate, never charge a payment.
	s.payments.mu.RLock()
	count := len(s.payments.entries)
	s.payments.mu.RUnlock()
	result, ok := s.reports.start(mode, count)
	if !ok {
		fail(w, http.StatusServiceUnavailable, "REPORT_LIMIT")
		return
	}
	w.Header().Set("Location", "/reports/"+result.ID)
	w.Header().Set("Cache-Control", "no-store")
	respond(w, http.StatusAccepted, result)
}

func (reg *reportRegistry) start(mode string, count int) (report, bool) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.stop.Err() != nil {
		return report{}, false
	}
	now := time.Now()
	for id, job := range reg.jobs {
		if !job.expires.IsZero() && !now.Before(job.expires) {
			delete(reg.jobs, id)
		}
	}
	if len(reg.jobs) >= maxReports || reg.active >= maxPending {
		return report{}, false
	}
	result := report{ID: rand.Text(), Status: "PENDING"}
	delay := reportDelay
	if mode == "hold" {
		delay = reportDeadline
	}
	job := &reportJob{report: result, deadline: now.Add(delay)}
	var gate chan struct{}
	if mode == "hold" {
		gate = make(chan struct{})
		job.release = gate
	}
	reg.jobs[result.ID] = job
	reg.active++
	reg.workers.Go(func() {
		timer := time.NewTimer(time.Until(job.deadline))
		defer timer.Stop()
		select {
		case <-reg.stop.Done():
		case <-gate:
		case <-timer.C:
		}
		reg.mu.Lock()
		// A release accepted before the deadline wins even if both
		// timer and release are ready when the worker resumes.
		success := mode == "complete" || mode == "hold" && job.release == nil
		job.release = nil
		reg.mu.Unlock()

		// Keep the pending slot and snapshot private until confirmation.
		// Polls and other jobs must not wait for storage.
		completed := report{ID: result.ID, Status: "COMPLETED", Count: &count}
		if success && reg.write != nil {
			ctx, cancel := context.WithTimeout(reg.stop, defaultTimeout)
			success = ctx.Err() == nil && reg.write(ctx, completed) == nil && ctx.Err() == nil
			cancel()
		}

		reg.mu.Lock()
		defer reg.mu.Unlock()
		reg.active--
		if reg.stop.Err() != nil {
			return
		}
		job.report.Status = "FAILED"
		if success {
			job.report = completed
		}
		job.expires = time.Now().Add(reportLifetime)
	})
	return result, true
}

// GET reads a snapshot. No timer advances and no work starts on a poll.
func (reg *reportRegistry) status(w http.ResponseWriter, r *http.Request) {
	reg.mu.Lock()
	job := reg.jobs[r.PathValue("id")]
	if job == nil || !job.expires.IsZero() && !time.Now().Before(job.expires) {
		reg.mu.Unlock()
		fail(w, http.StatusNotFound, "REPORT_NOT_FOUND")
		return
	}
	result := job.report
	reg.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	respond(w, http.StatusOK, result)
}

func (reg *reportRegistry) release(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery || !emptySignal(r) {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	reg.mu.Lock()
	job := reg.jobs[r.PathValue("id")]
	switch {
	case job == nil || !job.expires.IsZero() && !time.Now().Before(job.expires):
		reg.mu.Unlock()
		fail(w, http.StatusNotFound, "REPORT_NOT_FOUND")
	case job.release == nil || !time.Now().Before(job.deadline):
		reg.mu.Unlock()
		fail(w, http.StatusConflict, "REPORT_NOT_PENDING")
	default:
		close(job.release)
		job.release = nil
		reg.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}
}
