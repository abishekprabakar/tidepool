package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/abishekprabakar/tidepool/internal/client"
	"github.com/abishekprabakar/tidepool/internal/coordinator"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/logstore"
	"github.com/abishekprabakar/tidepool/internal/store"
	"github.com/abishekprabakar/tidepool/internal/worker"
)

const defaultCoordinatorURL = "http://localhost:8080"

// addCoordinatorFlag registers the flag every client command needs.
func addCoordinatorFlag(flags *flag.FlagSet) *string {
	return flags.String("coordinator", envOrDefault("TIDEPOOL_COORDINATOR", defaultCoordinatorURL),
		"base URL of the coordinator")
}

func newLogger(stderr io.Writer, verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))
}

// ------------------------------------------------------------ coordinator

// How long the coordinator waits for Postgres when it starts, and for open
// requests when it stops.
const (
	databaseStartupWait = 60 * time.Second
	shutdownWait        = 10 * time.Second
)

func runCoordinator(ctx context.Context, args []string, stderr io.Writer) int {
	defaults := coordinator.DefaultConfig()
	flags := flag.NewFlagSet("tidepool coordinator", flag.ContinueOnError)
	flags.SetOutput(stderr)
	listen := flags.String("listen", envOrDefault("TIDEPOOL_LISTEN", ":8080"), "address to serve HTTP on")
	databaseURL := flags.String("database-url", os.Getenv("TIDEPOOL_DATABASE_URL"),
		"Postgres connection URL (required), e.g. postgres://user:password@host:5432/tidepool")
	logDir := flags.String("log-dir", envOrDefault("TIDEPOOL_LOG_DIR", "out/logstore"), "directory for job logs")
	root := flags.String("root", envOrDefault("TIDEPOOL_ROOT", "."),
		"repository root, the directory that contains tb/manifest.yaml")
	leaseDuration := flags.Duration("lease", envDuration("TIDEPOOL_LEASE", defaults.LeaseDuration),
		"how long a job stays with a worker that sends no heartbeat")
	maxAttempts := flags.Int("max-attempts", defaults.MaxAttempts,
		"expired leases after which a job is given up with an error")
	nightlyDelay := flags.Duration("nightly-delay", envDuration("TIDEPOOL_NIGHTLY_DELAY", defaults.NightlyDelay),
		"how long a nightly job yields to premerge jobs; after waiting this long it goes ahead of new premerge jobs. 0 switches priorities off")
	maxReruns := flags.Int("reruns", envInt("TIDEPOOL_RERUNS", defaults.MaxReruns),
		"how many times a failing job is run again to see whether it is flaky. 0 switches flaky detection off")
	verbose := flags.Bool("verbose", false, "log every recorded result")
	if err := flags.Parse(args); err != nil {
		return exitError
	}
	logger := newLogger(stderr, *verbose)
	if *databaseURL == "" {
		fmt.Fprintln(stderr, "tidepool: --database-url or TIDEPOOL_DATABASE_URL is required")
		return exitError
	}

	// The manifest is read again for every submission. Reading it once here
	// reports a broken or missing file at startup instead of at the first
	// submission.
	manifestPath := filepath.Join(*root, "tb", "manifest.yaml")
	loadManifest := func() (*harness.Manifest, error) {
		return harness.LoadManifest(manifestPath)
	}
	manifest, err := loadManifest()
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}
	logs, err := logstore.Open(*logDir)
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}
	jobStore, err := openStoreWhenReady(ctx, *databaseURL, logger)
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}
	defer jobStore.Close()
	if err := jobStore.Migrate(ctx); err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}

	config := defaults
	config.LeaseDuration = *leaseDuration
	config.MaxAttempts = *maxAttempts
	config.NightlyDelay = *nightlyDelay
	config.MaxReruns = *maxReruns
	server, err := coordinator.New(jobStore, logs, loadManifest, config, logger)
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}
	go server.RunLeaseReaper(ctx)

	httpServer := &http.Server{
		Addr:              *listen,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Minute,
		WriteTimeout:      time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- httpServer.ListenAndServe() }()
	logger.Info("coordinator started", "listen", *listen, "lease", config.LeaseDuration,
		"max_attempts", config.MaxAttempts, "nightly_delay", config.NightlyDelay, "reruns", config.MaxReruns,
		"tests", len(manifest.TestNames()))

	select {
	case err := <-serveErr:
		fmt.Fprintf(stderr, "tidepool: serve HTTP: %v\n", err)
		return exitError
	case <-ctx.Done():
	}

	// Let requests that are in progress finish. The state is in Postgres, so
	// nothing else needs saving.
	shutdownContext, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()
	if err := httpServer.Shutdown(shutdownContext); err != nil {
		logger.Warn("shutdown did not finish cleanly", "error", err)
	}
	logger.Info("coordinator stopped")
	return exitOK
}

// openStoreWhenReady connects to Postgres, retrying for a while: when the
// whole stack starts together the database may need a few seconds.
func openStoreWhenReady(ctx context.Context, databaseURL string, logger *slog.Logger) (*store.Store, error) {
	deadline := time.Now().Add(databaseStartupWait)
	for {
		jobStore, err := store.Open(ctx, databaseURL)
		if err == nil {
			return jobStore, nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return nil, err
		}
		logger.Info("waiting for the database", "error", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// envDuration reads a duration such as "15s" from the environment. An unset
// variable gives the fallback. A malformed one is reported and then also
// gives the fallback.
func envDuration(name string, fallback time.Duration) time.Duration {
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tidepool: ignoring %s=%q: %v\n", name, value, err)
		return fallback
	}
	return parsed
}

// envInt reads a whole number from the environment. An unset variable gives
// the fallback. A malformed one is reported and then also gives the fallback.
func envInt(name string, fallback int) int {
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tidepool: ignoring %s=%q: %v\n", name, value, err)
		return fallback
	}
	return parsed
}

// ------------------------------------------------------------ worker

func runWorker(ctx context.Context, args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool worker", flag.ContinueOnError)
	flags.SetOutput(stderr)
	coordinatorURL := addCoordinatorFlag(flags)
	var loc locations
	addLocationFlags(flags, &loc)
	workerID := flags.String("id", os.Getenv("TIDEPOOL_WORKER_ID"), "name of this worker (default: the host name)")
	imageDigest := flags.String("image-digest", os.Getenv("TIDEPOOL_IMAGE_DIGEST"),
		"digest of the container image this worker runs in; part of every cache key. Without it the worker does not use the result cache")
	verbose := flags.Bool("verbose", false, "log debug messages")
	if err := flags.Parse(args); err != nil {
		return exitError
	}
	loc.applyDefaults()
	logger := newLogger(stderr, *verbose)

	if *workerID == "" {
		hostname, err := os.Hostname()
		if err != nil {
			fmt.Fprintf(stderr, "tidepool: cannot determine the host name; pass --id: %v\n", err)
			return exitError
		}
		*workerID = hostname
	}

	// The manifest is read again for every job. Reading it once here reports
	// a broken or missing file at startup.
	if _, err := loc.loadManifest(); err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}
	builder, err := harness.NewBuilder(ctx, loc.root, loc.buildDir)
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}
	runner := harness.NewLiveRunner(builder)

	// Job logs are kept here only while a job runs; the coordinator stores
	// them. The directory is per worker so workers can share an out-dir.
	scratchDir := filepath.Join(loc.outDir, "worker-"+*workerID)
	config := worker.DefaultConfig(*workerID, scratchDir)
	config.ImageDigest = *imageDigest
	jobWorker, err := worker.New(config, client.New(*coordinatorURL), runner, logger)
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}

	logger.Info("worker configured", "worker", *workerID, "coordinator", *coordinatorURL,
		"simulator", builder.SimulatorVersion())
	jobWorker.Run(ctx)
	return exitOK
}

// ------------------------------------------------------------ ping

func runPing(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool ping", flag.ContinueOnError)
	flags.SetOutput(stderr)
	coordinatorURL := addCoordinatorFlag(flags)
	if err := flags.Parse(args); err != nil {
		return exitError
	}

	pingContext, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := client.New(*coordinatorURL).Ping(pingContext)
	if err != nil {
		var statusErr *client.StatusError
		if errors.As(err, &statusErr) {
			fmt.Fprintf(stderr, "tidepool: coordinator at %s is not healthy: %s\n", *coordinatorURL, statusErr.Message)
		} else {
			fmt.Fprintf(stderr, "tidepool: cannot reach the coordinator at %s: %v\n", *coordinatorURL, err)
		}
		return exitError
	}
	fmt.Fprintf(stdout, "coordinator at %s is up\n", *coordinatorURL)
	return exitOK
}
