// Package worker runs jobs for a coordinator. A worker keeps no state of its
// own: it asks for a job, runs it while sending heartbeats, hands in the
// result and asks again. If it dies, the lease on its job runs out and the
// coordinator gives the job to another worker.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
	"github.com/abishekprabakar/tidepool/internal/harness"
)

// Coordinator is the part of the REST client a worker uses. *client.Client
// implements it.
type Coordinator interface {
	Claim(ctx context.Context, workerID string) (*api.Lease, error)
	Heartbeat(ctx context.Context, jobID int64, leaseToken string) error
	CacheLookup(ctx context.Context, jobID int64, leaseToken string, environment api.CacheEnvironment) (api.CacheLookupResponse, error)
	Report(ctx context.Context, jobID int64, report api.ResultReport) error
}

// Runner describes and runs tests. *harness.LiveRunner implements it.
type Runner interface {
	// Facts returns what a job's result depends on in this checkout, as the
	// files are right now, without building or running anything.
	Facts(test string, cycleBudget uint64) (harness.JobFacts, error)
	Run(ctx context.Context, request harness.RunRequest) (harness.Result, error)
}

// Config holds a worker's settings.
type Config struct {
	// ID names the worker in leases and logs. It must be unique among the
	// workers of one coordinator.
	ID string
	// LogDir is a scratch directory for the logs of jobs while they run.
	LogDir string
	// ImageDigest identifies the container image this worker runs in. It is
	// part of every cache key. A worker that does not know it cannot say
	// which compiler and harness produced a result, so with an empty
	// ImageDigest the worker runs every job and never touches the cache.
	ImageDigest string
	// PollInterval is how long to wait before asking again when the queue is
	// empty.
	PollInterval time.Duration
	// RetryInterval is how long to wait after a request to the coordinator
	// failed.
	RetryInterval time.Duration
	// ReportTimeout is how long to keep trying to hand in a result while the
	// coordinator cannot be reached.
	ReportTimeout time.Duration
}

// DefaultConfig returns the settings used when no flags are given.
func DefaultConfig(id string, logDir string) Config {
	return Config{
		ID:            id,
		LogDir:        logDir,
		PollInterval:  500 * time.Millisecond,
		RetryInterval: time.Second,
		ReportTimeout: time.Minute,
	}
}

// fallbackHeartbeatInterval is used when a lease does not say how often to
// send heartbeats.
const fallbackHeartbeatInterval = time.Second

// Worker runs jobs one at a time.
type Worker struct {
	config      Config
	coordinator Coordinator
	runner      Runner
	logger      *slog.Logger
	// platform is the operating system and CPU architecture, e.g.
	// "linux/arm64". It is part of every cache key.
	platform string
}

// New returns a Worker.
func New(config Config, coordinator Coordinator, runner Runner, logger *slog.Logger) (*Worker, error) {
	if config.ID == "" {
		return nil, errors.New("worker id is empty")
	}
	if config.PollInterval <= 0 || config.RetryInterval <= 0 || config.ReportTimeout <= 0 {
		return nil, errors.New("worker intervals must be positive")
	}
	if err := os.MkdirAll(config.LogDir, 0o755); err != nil {
		return nil, fmt.Errorf("create worker log directory: %w", err)
	}
	return &Worker{
		config:      config,
		coordinator: coordinator,
		runner:      runner,
		logger:      logger.With("worker", config.ID),
		platform:    runtime.GOOS + "/" + runtime.GOARCH,
	}, nil
}

// Run asks for jobs and runs them until ctx is cancelled. A job that is
// running at that moment, or was just handed out, is finished and reported
// before Run returns, so a normal shutdown wastes no work and leaves no
// lease behind.
func (w *Worker) Run(ctx context.Context) {
	if w.config.ImageDigest == "" {
		w.logger.Warn("worker started without an image digest: it will run every job and not use the result cache")
	} else {
		w.logger.Info("worker started", "image_digest", w.config.ImageDigest, "platform", w.platform)
	}
	for ctx.Err() == nil {
		// The request is deliberately not cancelled by a shutdown. If it
		// were, the coordinator could grant a lease whose reply is thrown
		// away, and the job would sit idle until that lease expired.
		lease, err := w.coordinator.Claim(context.Background(), w.config.ID)
		if err != nil {
			w.logger.Warn("could not ask for a job; will try again", "error", err)
			sleep(ctx, w.config.RetryInterval)
			continue
		}
		if lease == nil {
			sleep(ctx, w.config.PollInterval)
			continue
		}
		w.runJob(lease)
	}
	w.logger.Info("worker stopped")
}

// sleep waits for the duration or until ctx is cancelled.
func sleep(ctx context.Context, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// runJob runs one leased job and hands in its result.
func (w *Worker) runJob(lease *api.Lease) {
	logger := w.logger.With("job", lease.JobID, "test", lease.Test, "seed", lease.Seed,
		"run", lease.Run, "attempt", lease.Attempt)
	logPath := filepath.Join(w.config.LogDir, fmt.Sprintf("job-%d-attempt-%d.log", lease.JobID, lease.Attempt))
	defer os.Remove(logPath)

	// The run is not tied to the worker's own context: a shutdown lets the
	// job finish. It is cancelled only when the lease is lost.
	runContext, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	// Heartbeats continue until the result is handed in, not just until the
	// simulation ends, so the lease cannot run out while a report is being
	// retried.
	var leaseLost atomic.Bool
	stopHeartbeats := w.startHeartbeats(lease, logger, func() {
		leaseLost.Store(true)
		cancelRun()
	})
	defer stopHeartbeats()

	if w.finishedByCache(lease, logger) {
		return
	}

	result, runErr := w.runner.Run(runContext, harness.RunRequest{
		Test:        lease.Test,
		Seed:        lease.Seed,
		CycleBudget: lease.CycleBudget,
		Faults:      lease.Faults,
		LogPath:     logPath,
	})
	if leaseLost.Load() {
		logger.Warn("lease lost while running; the result is discarded")
		return
	}

	report := buildReport(lease, result, runErr, logPath)
	if report.Result.BuildRetries > 0 {
		logger.Warn("the model build needed a retry", "build_retries", report.Result.BuildRetries)
	}
	if runErr != nil {
		logger.Error("could not run the job; reporting it as an error", "error", runErr)
	}
	w.report(lease, report, logger)
}

// finishedByCache asks the coordinator whether the job's result is already
// known. It returns true if there is nothing left for this worker to do: the
// coordinator completed the job with a stored result, or the lease is gone.
//
// Anything that keeps the worker from asking, or from getting an answer,
// makes it run the job without the cache. That is always safe: a job that
// ran without a cache lookup is never stored in the cache.
func (w *Worker) finishedByCache(lease *api.Lease, logger *slog.Logger) bool {
	// The coordinator is asked even when the answer will be "bypass", for a
	// regression that does not use the cache or for a rerun: the lookup is
	// also how the coordinator learns the job's cache key, which it
	// quarantines if the job turns out to be flaky.
	if w.config.ImageDigest == "" {
		return false
	}

	facts, err := w.runner.Facts(lease.Test, lease.CycleBudget)
	if err != nil {
		// For example a source file is missing. The run that follows
		// reports the problem properly.
		logger.Warn("cannot describe the job for the cache; running it without the cache", "error", err)
		return false
	}
	environment := api.CacheEnvironment{
		ModelFingerprint: facts.ModelFingerprint,
		SimulatorVersion: facts.SimulatorVersion,
		CycleBudget:      facts.CycleBudget,
		TimeoutSeconds:   facts.TimeoutSeconds,
		FaultKinds:       facts.FaultKinds,
		ImageDigest:      w.config.ImageDigest,
		Platform:         w.platform,
	}

	response, err := w.coordinator.CacheLookup(context.Background(), lease.JobID, lease.Token, environment)
	if errors.Is(err, api.ErrLeaseLost) {
		logger.Warn("lease lost before the job started")
		return true
	}
	if err != nil {
		logger.Warn("cache lookup failed; running the job without the cache", "error", err)
		return false
	}

	switch response.Outcome {
	case api.CacheHit:
		logger.Info("job finished from the cache", "cache_key", response.CacheKey)
		return true
	case api.CacheAudit:
		logger.Info("cache hit chosen for an audit; running the job to check the stored result", "cache_key", response.CacheKey)
	}
	return false
}

// startHeartbeats extends the lease at the interval the coordinator asked
// for, in the background. If the coordinator says the lease is no longer
// valid, onLeaseLost is called once and the heartbeats end. The returned
// function stops the heartbeats and waits for the goroutine to finish.
func (w *Worker) startHeartbeats(lease *api.Lease, logger *slog.Logger, onLeaseLost func()) (stop func()) {
	heartbeatContext, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})

	go func() {
		defer close(finished)
		interval := time.Duration(lease.HeartbeatSeconds * float64(time.Second))
		if interval <= 0 {
			// A ticker cannot have a zero interval. The coordinator always
			// sends one; this only guards against a malformed lease.
			interval = fallbackHeartbeatInterval
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatContext.Done():
				return
			case <-ticker.C:
			}
			err := w.coordinator.Heartbeat(heartbeatContext, lease.JobID, lease.Token)
			if errors.Is(err, api.ErrLeaseLost) {
				onLeaseLost()
				return
			}
			if err != nil && heartbeatContext.Err() == nil {
				// The coordinator may be restarting. Keep trying: if the
				// lease does run out, the next heartbeat that gets through
				// or the result report will say so.
				logger.Warn("heartbeat failed; will try again", "error", err)
			}
		}
	}()

	return func() {
		cancel()
		<-finished
	}
}

// buildReport turns what the runner returned into the report for the
// coordinator, including the log.
func buildReport(lease *api.Lease, result harness.Result, runErr error, logPath string) api.ResultReport {
	// The log may be missing if the run failed before creating it.
	logData, _ := os.ReadFile(logPath)

	report := api.ResultReport{LeaseToken: lease.Token}
	if runErr != nil {
		// The harness could not run the test at all. That is still an
		// outcome of the job: report it, so the job ends with an error
		// instead of being retried until its attempts run out.
		message := fmt.Sprintf("%%Error: [worker] could not run the test: %s", firstLine(runErr.Error()))
		report.Result = api.JobResult{
			Status:         harness.StatusError,
			FailureKind:    api.FailureHarnessError,
			FailureMessage: message,
		}
		logData = append(logData, []byte(message+"\n"+runErr.Error()+"\n")...)
	} else {
		report.Result = api.ResultFromHarness(result)
	}
	report.Log = string(shortenLog(logData, api.MaxLogBytes))
	return report
}

// report hands in a result. It retries while the coordinator cannot be
// reached, and gives up when the coordinator rejects the result or the
// timeout passes. Giving up is safe: the lease runs out and the job is run
// again by some worker.
func (w *Worker) report(lease *api.Lease, report api.ResultReport, logger *slog.Logger) {
	deadline := time.Now().Add(w.config.ReportTimeout)
	for {
		err := w.coordinator.Report(context.Background(), lease.JobID, report)
		if err == nil {
			logger.Info("job finished", "status", report.Result.Status, "failure_kind", report.Result.FailureKind,
				"wall_seconds", report.Result.WallSeconds)
			return
		}
		if errors.Is(err, api.ErrLeaseLost) {
			logger.Warn("the coordinator rejected the result because the lease was lost; the result is discarded")
			return
		}
		if rejected(err) {
			logger.Error("the coordinator rejected the result; the job will be run again when its lease expires", "error", err)
			return
		}
		if time.Now().After(deadline) {
			logger.Error("could not hand in the result in time; giving up", "error", err)
			return
		}
		logger.Warn("could not hand in the result; will try again", "error", err)
		time.Sleep(w.config.RetryInterval)
	}
}

// rejected reports whether the coordinator received the request and refused
// it, as opposed to being unreachable or failing internally. Sending a
// refused request again cannot help.
func rejected(err error) bool {
	var statusErr *client.StatusError
	return errors.As(err, &statusErr) && !statusErr.Temporary()
}

// firstLine returns text up to its first line break.
func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	return line
}

// shortenMarkerReserve is the room kept for the line that shortenLog inserts.
const shortenMarkerReserve = 80

// shortenLog returns a log of at most limit bytes. A log that is too long
// keeps its beginning, which says how the run was set up, and its end, which
// says how it finished; a line in between says how much was cut.
func shortenLog(log []byte, limit int) []byte {
	if len(log) <= limit {
		return log
	}
	keep := limit - shortenMarkerReserve
	if keep <= 0 {
		return log[:limit]
	}
	headLength := keep / 4
	tailLength := keep - headLength
	marker := fmt.Sprintf("\n[worker] log shortened: %d bytes removed here\n", len(log)-keep)

	shortened := make([]byte, 0, limit)
	shortened = append(shortened, log[:headLength]...)
	shortened = append(shortened, marker...)
	shortened = append(shortened, log[len(log)-tailLength:]...)
	return shortened
}
