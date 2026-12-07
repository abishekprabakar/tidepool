// Package coordinator is the HTTP server that accepts regressions, hands jobs
// to workers under leases, and records their results. All of its state is in
// Postgres (internal/store) and the log directory (internal/logstore), so it
// can be restarted at any time.
package coordinator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/abishekprabakar/tidepool/internal/dashboard"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/logstore"
	"github.com/abishekprabakar/tidepool/internal/store"
)

// Config holds the coordinator's timing and retry settings.
type Config struct {
	// LeaseDuration is how long a job stays with a worker that sends no
	// heartbeat. It is also how long a dead worker's job waits before
	// another worker can take it.
	LeaseDuration time.Duration
	// ReapInterval is how often expired leases are looked for.
	ReapInterval time.Duration
	// MaxAttempts is how many of a job's leases may expire before the job
	// is given up with an error result.
	MaxAttempts int
	// NightlyDelay is how much later than a premerge job a nightly job is
	// ranked in the queue. A premerge job goes ahead of nightly jobs queued
	// less than this long before it; a nightly job that has waited longer
	// goes ahead of new premerge jobs. Zero switches priorities off.
	NightlyDelay time.Duration
	// MaxReruns is how many times a failing job is run again. If the runs
	// disagree, the job is flaky. Zero switches flaky detection off.
	MaxReruns int
}

// DefaultConfig returns the settings used when no flags are given.
func DefaultConfig() Config {
	return Config{
		LeaseDuration: 15 * time.Second,
		ReapInterval:  time.Second,
		MaxAttempts:   3,
		NightlyDelay:  15 * time.Minute,
		MaxReruns:     2,
	}
}

func (c Config) validate() error {
	if c.LeaseDuration < time.Second {
		return errors.New("lease duration must be at least one second")
	}
	if c.ReapInterval <= 0 {
		return errors.New("reap interval must be positive")
	}
	if c.MaxAttempts < 1 {
		return errors.New("max attempts must be at least 1")
	}
	if c.NightlyDelay < 0 {
		return errors.New("nightly delay must not be negative")
	}
	if c.MaxReruns < 0 {
		return errors.New("max reruns must not be negative")
	}
	return nil
}

// heartbeatsPerLease is how many heartbeats a worker sends per lease period.
// With three, a lease survives two lost heartbeats in a row.
const heartbeatsPerLease = 3

// ManifestLoader returns the current manifest. The coordinator calls it for
// every submission, so a test added to tb/manifest.yaml can be submitted
// without restarting anything.
type ManifestLoader func() (*harness.Manifest, error)

// Server implements the coordinator's REST API.
type Server struct {
	store        *store.Store
	logs         *logstore.Store
	loadManifest ManifestLoader
	config       Config
	logger       *slog.Logger

	// dashboard renders the web pages.
	dashboard *dashboard.Dashboard

	// now is the clock for every lease decision. Tests replace it.
	now func() time.Time
	// random decides which cache hits are audited. It returns values in
	// [0, 1). Tests replace it.
	random func() float64
}

// New returns a Server. The manifest is used to check that submitted
// regressions name tests that exist.
func New(jobStore *store.Store, logs *logstore.Store, loadManifest ManifestLoader, config Config, logger *slog.Logger) (*Server, error) {
	if err := config.validate(); err != nil {
		return nil, fmt.Errorf("coordinator config: %w", err)
	}
	pages, err := dashboard.New(jobStore, logs, logger, time.Now)
	if err != nil {
		return nil, err
	}
	return &Server{
		store:        jobStore,
		logs:         logs,
		loadManifest: loadManifest,
		config:       config,
		logger:       logger,
		dashboard:    pages,
		now:          time.Now,
		random:       rand.Float64,
	}, nil
}

// SetClock replaces the server's clock. It is meant for tests, which use it
// to step past a lease's expiry without waiting.
func (s *Server) SetClock(now func() time.Time) {
	s.now = now
	s.dashboard.SetClock(now)
}

// SetRandom replaces the source of randomness for cache audits. It is meant
// for tests, which use it to decide exactly which hits are audited.
func (s *Server) SetRandom(random func() float64) {
	s.random = random
}

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// The web pages, for people.
	s.dashboard.Register(mux)

	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /metrics", s.handlePrometheus)
	mux.HandleFunc("GET /api/v1/info", s.handleInfo)

	// For people and the CLI.
	mux.HandleFunc("POST /api/v1/regressions", s.handleSubmit)
	mux.HandleFunc("GET /api/v1/regressions", s.handleListRegressions)
	mux.HandleFunc("GET /api/v1/regressions/{id}", s.handleRegressionStatus)
	mux.HandleFunc("GET /api/v1/regressions/{id}/metrics", s.handleRegressionMetrics)
	mux.HandleFunc("GET /api/v1/regressions/{id}/jobs", s.handleListJobs)
	mux.HandleFunc("GET /api/v1/regressions/{id}/attempts", s.handleListAttempts)
	mux.HandleFunc("GET /api/v1/regressions/{id}/failures", s.handleFailureGroups)
	mux.HandleFunc("GET /api/v1/regressions/{id}/tests", s.handleRegressionTestStats)
	mux.HandleFunc("GET /api/v1/tests", s.handleTestStats)
	mux.HandleFunc("GET /api/v1/jobs/{id}", s.handleGetJob)
	mux.HandleFunc("GET /api/v1/jobs/{id}/log", s.handleJobLog)
	mux.HandleFunc("GET /api/v1/cache/{key}", s.handleCacheEntry)

	// For workers.
	mux.HandleFunc("POST /api/v1/leases", s.handleClaim)
	mux.HandleFunc("POST /api/v1/jobs/{id}/heartbeat", s.handleHeartbeat)
	mux.HandleFunc("POST /api/v1/jobs/{id}/cache-lookup", s.handleCacheLookup)
	mux.HandleFunc("POST /api/v1/jobs/{id}/result", s.handleResult)
	return noSniff(mux)
}

// noSniff tells browsers to believe the Content-Type of every reply. A job's
// log is served as plain text and holds whatever the test printed. Without
// this header a browser may decide that such a log looks like HTML and
// treat it as a page.
func noSniff(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// ExpireLeases requeues every job whose lease has run out and returns how
// many leases it ended.
func (s *Server) ExpireLeases(ctx context.Context) (int, error) {
	expired, err := s.store.ExpireLeases(ctx, s.now(), s.config.MaxAttempts)
	if err != nil {
		return 0, err
	}
	for _, lease := range expired {
		if lease.Abandoned {
			s.logger.Error("job given up: too many of its leases expired",
				"job", lease.JobID, "worker", lease.WorkerID, "expired_leases", lease.Expired)
			continue
		}
		s.logger.Warn("lease expired, job requeued",
			"job", lease.JobID, "worker", lease.WorkerID, "attempt", lease.Attempt)
	}
	return len(expired), nil
}

// RunLeaseReaper expires leases every ReapInterval until ctx is cancelled.
//
// It waits one full lease period before the first pass. After a coordinator
// restart, leases may have run out while nobody was there to take the
// heartbeats; the wait gives every worker that is still alive time to send
// one before its job is taken away.
func (s *Server) RunLeaseReaper(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(s.config.LeaseDuration):
	}

	ticker := time.NewTicker(s.config.ReapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.ExpireLeases(ctx); err != nil && ctx.Err() == nil {
				s.logger.Error("expire leases", "error", err)
			}
		}
	}
}
