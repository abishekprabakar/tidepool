package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/client"
	"github.com/abishekprabakar/tidepool/internal/harness"
	"github.com/abishekprabakar/tidepool/internal/verify"
)

// How often "submit --wait" asks for progress, and how many failed requests
// in a row it tolerates before giving up (a coordinator restart takes a few
// seconds).
const (
	waitPollInterval    = 500 * time.Millisecond
	waitMaxPollFailures = 60
)

// auditPercentFromFile is the default of --audit-percent. It is not a valid
// percentage, so it can be told apart from any value the user gives.
const auditPercentFromFile = -1

// printClientError explains a failed request in one line.
func printClientError(stderr io.Writer, coordinatorURL string, err error) {
	var statusErr *client.StatusError
	if errors.As(err, &statusErr) {
		fmt.Fprintf(stderr, "tidepool: %s\n", statusErr.Message)
		return
	}
	fmt.Fprintf(stderr, "tidepool: cannot reach the coordinator at %s: %v\n", coordinatorURL, err)
}

// ------------------------------------------------------------ submit

func runSubmit(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool submit", flag.ContinueOnError)
	flags.SetOutput(stderr)
	coordinatorURL := addCoordinatorFlag(flags)
	wait := flags.Bool("wait", false, "wait until the regression has finished and show its progress")
	noCache := flags.Bool("no-cache", false, "run every job; neither read nor write the result cache")
	auditPercent := flags.Float64("audit-percent", auditPercentFromFile,
		"run this percentage of cache hits again and compare with the stored result (default: the file's cache_audit_percent)")
	positional, err := parseInterleaved(flags, args)
	if err != nil {
		return exitError
	}
	if len(positional) != 1 {
		fmt.Fprintln(stderr, "usage: tidepool submit FILE [--wait] [--no-cache] [--audit-percent N] [--coordinator URL]")
		return exitError
	}

	spec, err := api.LoadSpecFile(positional[0])
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
	}
	// The flags override what the file says.
	if *noCache {
		spec.NoCache = true
	}
	if *auditPercent != auditPercentFromFile {
		spec.CacheAuditPercent = *auditPercent
	}
	coordinator := client.New(*coordinatorURL)
	reply, err := coordinator.Submit(ctx, spec)
	if err != nil {
		printClientError(stderr, *coordinatorURL, err)
		return exitError
	}
	fmt.Fprintf(stdout, "regression %d submitted: %d jobs (%d tests x %d seeds), priority %s\n",
		reply.RegressionID, reply.Jobs, len(spec.Tests), spec.Seeds.Count, spec.Priority)
	if !*wait {
		fmt.Fprintf(stdout, "follow it with: tidepool status %d\n", reply.RegressionID)
		return exitOK
	}

	status, err := waitForRegression(ctx, coordinator, reply.RegressionID, stdout)
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintf(stderr, "tidepool: stopped waiting; regression %d keeps running\n", reply.RegressionID)
		} else {
			printClientError(stderr, *coordinatorURL, err)
		}
		return exitError
	}
	fmt.Fprintln(stdout)
	printStatus(stdout, status)
	if err := printStatusDetails(ctx, coordinator, status, stdout); err != nil {
		printClientError(stderr, *coordinatorURL, err)
		return exitError
	}
	return exitCodeForStatus(status)
}

// printStatusDetails prints what the counts of a status only hint at: the
// tests that had flaky jobs, and the audit mismatches. Both need a second
// request, which is only made if there is something to show.
func printStatusDetails(ctx context.Context, coordinator *client.Client, status api.RegressionStatus, stdout io.Writer) error {
	if err := printTimings(ctx, coordinator, status, stdout); err != nil {
		return err
	}
	if err := printFlakyTests(ctx, coordinator, status, stdout); err != nil {
		return err
	}
	if status.Failed+status.Flaky+status.Errors > 0 {
		fmt.Fprintf(stdout, "\nfailures grouped by cause: tidepool triage %d\n", status.ID)
	}
	return printAuditMismatches(ctx, coordinator, status, stdout)
}

// printTimings prints where the jobs of a regression spent their time. It
// prints nothing until a job has a result.
func printTimings(ctx context.Context, coordinator *client.Client, status api.RegressionStatus, stdout io.Writer) error {
	metrics, err := coordinator.RegressionMetrics(ctx, status.ID)
	if err != nil {
		return err
	}
	if metrics.Jobs == 0 {
		return nil
	}
	fmt.Fprintf(stdout, "  time per job    %10s %10s %10s   (%d jobs with a result, %d workers)\n",
		"median", "95th pct", "longest", metrics.Jobs, metrics.Workers)
	rows := []struct {
		label        string
		distribution api.Distribution
	}{
		{"queue wait", metrics.QueueWait},
		{"cache lookup", metrics.CacheLookup},
		{"simulation", metrics.Simulation},
		{"turnaround", metrics.Turnaround},
	}
	for _, row := range rows {
		fmt.Fprintf(stdout, "    %-13s %9.3fs %9.3fs %9.3fs\n",
			row.label, row.distribution.Median, row.distribution.P95, row.distribution.Max)
	}
	return nil
}

// waitForRegression polls until the regression has finished, printing a line
// whenever the number of finished jobs changes.
func waitForRegression(ctx context.Context, coordinator *client.Client, regressionID int64, stdout io.Writer) (api.RegressionStatus, error) {
	lastDone := -1
	failures := 0
	for {
		status, err := coordinator.RegressionStatus(ctx, regressionID)
		if err != nil {
			failures++
			if ctx.Err() != nil || errors.Is(err, api.ErrNotFound) || failures > waitMaxPollFailures {
				return api.RegressionStatus{}, err
			}
		} else {
			failures = 0
			if status.Done != lastDone {
				lastDone = status.Done
				fmt.Fprintf(stdout, "  %6.1fs  done %d/%d  running %d  queued %d  failed %d  flaky %d\n",
					status.ElapsedSeconds, status.Done, status.Jobs, status.Leased, status.Queued,
					status.Failed+status.Errors, status.Flaky)
			}
			if status.Finished {
				return status, nil
			}
		}

		select {
		case <-ctx.Done():
			return api.RegressionStatus{}, ctx.Err()
		case <-time.After(waitPollInterval):
		}
	}
}

// exitCodeForStatus is 0 when the regression has finished, no job failed or
// ended in an error, and no cache audit found a stored result that could not
// be reproduced.
//
// A flaky job does not make the exit status non-zero: it failed and then
// passed when run again, and the point of telling flaky failures from real
// ones is that only the real ones stop a merge. Flaky jobs are still listed
// in the output. An audit mismatch does make it non-zero, because it needs a
// person to look at it even if the re-run itself passed.
func exitCodeForStatus(status api.RegressionStatus) int {
	clean := status.Failed == 0 && status.Errors == 0 && status.AuditMismatched == 0
	if status.Finished && clean && status.Passed+status.Flaky == status.Jobs {
		return exitOK
	}
	return exitFailed
}

// ------------------------------------------------------------ status

func runStatus(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool status", flag.ContinueOnError)
	flags.SetOutput(stderr)
	coordinatorURL := addCoordinatorFlag(flags)
	showFailures := flags.Bool("failures", false, "also list the jobs that did not pass")
	showJobs := flags.Bool("jobs", false, "also list every job")
	asJSON := flags.Bool("json", false, "print the status as JSON")
	positional, err := parseInterleaved(flags, args)
	if err != nil {
		return exitError
	}
	regressionID, ok := parseID(positional)
	if !ok {
		fmt.Fprintln(stderr, "usage: tidepool status REGRESSION-ID [--failures] [--jobs] [--json] [--coordinator URL]")
		return exitError
	}

	coordinator := client.New(*coordinatorURL)
	status, err := coordinator.RegressionStatus(ctx, regressionID)
	if err != nil {
		printClientError(stderr, *coordinatorURL, err)
		return exitError
	}
	if *asJSON {
		encoded, err := json.MarshalIndent(status, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "tidepool: encode status: %v\n", err)
			return exitError
		}
		fmt.Fprintln(stdout, string(encoded))
		return exitOK
	}
	printStatus(stdout, status)
	if err := printStatusDetails(ctx, coordinator, status, stdout); err != nil {
		printClientError(stderr, *coordinatorURL, err)
		return exitError
	}

	if *showFailures || *showJobs {
		jobs, err := coordinator.Jobs(ctx, regressionID)
		if err != nil {
			printClientError(stderr, *coordinatorURL, err)
			return exitError
		}
		fmt.Fprintln(stdout)
		printJobs(stdout, jobs, *showJobs)
	}
	return exitOK
}

// parseID reads the single positional argument as a positive id.
func parseID(positional []string) (int64, bool) {
	if len(positional) != 1 {
		return 0, false
	}
	id, err := strconv.ParseInt(positional[0], 10, 64)
	if err != nil || id < 1 {
		return 0, false
	}
	return id, true
}

func printStatus(stdout io.Writer, status api.RegressionStatus) {
	state := "running"
	elapsed := "since submission"
	if status.Finished {
		state = "finished"
		elapsed = "from submission to the last result"
	}
	fmt.Fprintf(stdout, "regression %d %q (%s): %s, %.1fs %s\n",
		status.ID, status.Name, status.Priority, state, status.ElapsedSeconds, elapsed)
	fmt.Fprintf(stdout, "  jobs            %d: %d queued, %d running, %d done\n",
		status.Jobs, status.Queued, status.Leased, status.Done)
	fmt.Fprintf(stdout, "  results         %d passed, %d failed, %d flaky, %d errors\n",
		status.Passed, status.Failed, status.Flaky, status.Errors)
	if status.MaxReruns == 0 {
		fmt.Fprintln(stdout, "  reruns          off (a failing job is not run again, so flaky jobs are not detected)")
	} else {
		fmt.Fprintf(stdout, "  reruns          %d (a failing job is run again up to %d times; runs that disagree make it flaky)\n",
			status.Reruns, status.MaxReruns)
	}
	printCacheStatus(stdout, status)
	fmt.Fprintf(stdout, "  expired leases  %d (a worker stopped responding and its job was requeued)\n",
		status.ExpiredLeases)
	fmt.Fprintf(stdout, "  build retries   %d (a model compile run failed and was run again)\n",
		status.BuildRetries)
}

// printCacheStatus prints what the result cache did and how the audit of its
// hits went.
func printCacheStatus(stdout io.Writer, status api.RegressionStatus) {
	if status.NoCache {
		fmt.Fprintf(stdout, "  cache           bypassed for this regression (--no-cache); %d jobs ran\n", status.CacheBypassed)
		return
	}
	fmt.Fprintf(stdout, "  cache           %d hits, %d misses, %d hits re-run for audit, %d bypassed\n",
		status.CacheHits, status.CacheMisses, status.CacheAudited, status.CacheBypassed)
	if status.CacheAuditPercent == 0 {
		fmt.Fprintln(stdout, "  cache audit     off (set --audit-percent to re-run a share of the hits)")
		return
	}
	fmt.Fprintf(stdout, "  cache audit     %g%% of hits re-run: %d matched, %d MISMATCHED, %d inconclusive\n",
		status.CacheAuditPercent, status.AuditMatched, status.AuditMismatched, status.AuditInconclusive)
}

// printAuditMismatches lists the jobs whose audit re-run did not reproduce
// the stored result. It prints nothing if there are none.
func printAuditMismatches(ctx context.Context, coordinator *client.Client, status api.RegressionStatus, stdout io.Writer) error {
	if status.AuditMismatched == 0 {
		return nil
	}
	jobs, err := coordinator.Jobs(ctx, status.ID)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "CACHE AUDIT MISMATCH: these stored results were not reproduced by a fresh run.")
	fmt.Fprintln(stdout, "They have been withdrawn from the cache. Either the test is not deterministic,")
	fmt.Fprintln(stdout, "or something that affects its result is missing from the cache key.")
	for _, job := range jobs {
		if job.AuditOutcome != api.AuditMismatch {
			continue
		}
		fmt.Fprintf(stdout, "  job %-6d %-13s seed=%-6d %s\n", job.ID, job.Test, job.Seed, job.AuditDetail)
	}
	return nil
}

// printJobs lists jobs: all of them, or only those that are done and did not
// pass.
func printJobs(stdout io.Writer, jobs []api.Job, all bool) {
	listed := 0
	for _, job := range jobs {
		didNotPass := job.State == api.JobDone && job.Status != harness.StatusPass
		if !all && !didNotPass {
			continue
		}
		listed++
		verdict := job.State
		if job.State == api.JobDone {
			verdict = job.Status
		}
		fmt.Fprintf(stdout, "job %-6d %-13s seed=%-6d %-7s runs=%d", job.ID, job.Test, job.Seed, verdict, job.Runs)
		if job.Attempts != job.Runs {
			// More leases than runs: a worker died and the run was repeated.
			fmt.Fprintf(stdout, " leases=%d", job.Attempts)
		}
		if job.CacheOutcome != "" {
			fmt.Fprintf(stdout, " cache=%s", job.CacheOutcome)
		}
		if job.WorkerID != "" {
			fmt.Fprintf(stdout, " worker=%s", job.WorkerID)
		}
		fmt.Fprintln(stdout)
		if didNotPass {
			fmt.Fprintf(stdout, "           %s [%s]: %s\n", job.FailureKind, job.FailureSignature, job.FailureMessage)
		}
	}
	if listed == 0 {
		fmt.Fprintln(stdout, "no jobs to list: nothing has failed")
	}
}

// ------------------------------------------------------------ job

// runJob prints one job with every attempt made on it: who ran it, how it
// ended, and what the result cache did.
func runJob(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool job", flag.ContinueOnError)
	flags.SetOutput(stderr)
	coordinatorURL := addCoordinatorFlag(flags)
	asJSON := flags.Bool("json", false, "print everything the coordinator knows about the job, as JSON")
	positional, err := parseInterleaved(flags, args)
	if err != nil {
		return exitError
	}
	jobID, ok := parseID(positional)
	if !ok {
		fmt.Fprintln(stderr, "usage: tidepool job JOB-ID [--json] [--coordinator URL]")
		return exitError
	}

	detail, err := client.New(*coordinatorURL).Job(ctx, jobID)
	if err != nil {
		printClientError(stderr, *coordinatorURL, err)
		return exitError
	}
	if *asJSON {
		encoded, err := json.MarshalIndent(detail, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "tidepool: encode job: %v\n", err)
			return exitError
		}
		fmt.Fprintln(stdout, string(encoded))
		return exitOK
	}
	printJobDetail(stdout, detail)
	return exitOK
}

func printJobDetail(stdout io.Writer, detail api.JobDetail) {
	job := detail.Job
	verdict := job.State
	if job.State == api.JobDone {
		verdict = job.Status
	}
	fmt.Fprintf(stdout, "job %d: %s seed=%d, regression %d: %s\n", job.ID, job.Test, job.Seed, job.RegressionID, verdict)
	if job.FailureKind != "" {
		fmt.Fprintf(stdout, "  %s: %s\n", job.FailureKind, job.FailureMessage)
	}

	if job.FailureSignature != "" {
		fmt.Fprintf(stdout, "  failure signature %s\n", job.FailureSignature)
	}
	if job.Runs > 0 {
		fmt.Fprintf(stdout, "  time: %.3fs waiting in the queue, %.3fs cache lookup, %.3fs of simulation",
			job.QueueWaitSeconds, job.CacheLookupSeconds, job.SimulationSeconds)
		if job.State == api.JobDone {
			fmt.Fprintf(stdout, ", %.3fs from queued to verdict", job.TurnaroundSeconds)
		}
		fmt.Fprintln(stdout)
	}

	for _, attempt := range detail.Attempts {
		fmt.Fprintf(stdout, "  run %d, lease %d on worker %s: %s\n", attempt.Run, attempt.Number, attempt.WorkerID, attempt.Outcome)
		if attempt.Result != nil {
			result := attempt.Result
			fmt.Fprintf(stdout, "    result      %s, %d cycles, %.3fs of simulation\n", result.Status, result.Cycles, result.WallSeconds)
			if result.FailureKind != "" {
				fmt.Fprintf(stdout, "    failure     %s: %s\n", result.FailureKind, result.FailureMessage)
			}
			if !result.ModelReused {
				fmt.Fprintf(stdout, "    model       compiled in %.1fs, %d compile runs retried\n", result.BuildSeconds, result.BuildRetries)
			}
		}
		if attempt.CacheOutcome != "" {
			fmt.Fprintf(stdout, "    cache       %s", attempt.CacheOutcome)
			if attempt.CacheStored {
				fmt.Fprint(stdout, ", result stored")
			}
			fmt.Fprintln(stdout)
		}
		if attempt.CacheKey != "" {
			fmt.Fprintf(stdout, "    cache key   %s\n", attempt.CacheKey)
		}
		if attempt.CacheInputs != nil {
			inputs := attempt.CacheInputs
			fmt.Fprintf(stdout, "    key inputs  model %s, cycle budget %d, faults %s\n",
				inputs.ModelFingerprint[:min(16, len(inputs.ModelFingerprint))], inputs.CycleBudget, describeFaults(inputs.Faults != nil))
			fmt.Fprintf(stdout, "                image %s, %s, %s\n", inputs.ImageDigest, inputs.Platform, inputs.SimulatorVersion)
		}
		if attempt.AuditOutcome != "" {
			fmt.Fprintf(stdout, "    audit       %s", attempt.AuditOutcome)
			if attempt.AuditDetail != "" {
				fmt.Fprintf(stdout, ": %s", attempt.AuditDetail)
			}
			fmt.Fprintln(stdout)
		}
	}
}

func describeFaults(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}

// ------------------------------------------------------------ log

func runLog(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool log", flag.ContinueOnError)
	flags.SetOutput(stderr)
	coordinatorURL := addCoordinatorFlag(flags)
	run := flags.Int("run", 0, "for a job that was run again: which run's log to print (default: the run the verdict describes, the first failing one)")
	positional, err := parseInterleaved(flags, args)
	if err != nil {
		return exitError
	}
	jobID, ok := parseID(positional)
	if !ok || *run < 0 {
		fmt.Fprintln(stderr, "usage: tidepool log JOB-ID [--run N] [--coordinator URL]")
		return exitError
	}

	coordinator := client.New(*coordinatorURL)
	var log string
	if *run == 0 {
		log, err = coordinator.JobLog(ctx, jobID)
	} else {
		log, err = coordinator.JobRunLog(ctx, jobID, *run)
	}
	if errors.Is(err, api.ErrNotFound) {
		fmt.Fprintf(stderr, "tidepool: job %d does not exist, or has no result yet for the run asked for\n", jobID)
		return exitError
	}
	if err != nil {
		printClientError(stderr, *coordinatorURL, err)
		return exitError
	}
	fmt.Fprint(stdout, log)
	return exitOK
}

// ------------------------------------------------------------ verify

// runVerify checks a regression for lost or double-counted jobs, using only
// what the REST API returns.
func runVerify(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool verify", flag.ContinueOnError)
	flags.SetOutput(stderr)
	coordinatorURL := addCoordinatorFlag(flags)
	positional, err := parseInterleaved(flags, args)
	if err != nil {
		return exitError
	}
	regressionID, ok := parseID(positional)
	if !ok {
		fmt.Fprintln(stderr, "usage: tidepool verify REGRESSION-ID [--coordinator URL]")
		return exitError
	}

	coordinator := client.New(*coordinatorURL)
	status, err := coordinator.RegressionStatus(ctx, regressionID)
	if err != nil {
		printClientError(stderr, *coordinatorURL, err)
		return exitError
	}
	jobs, err := coordinator.Jobs(ctx, regressionID)
	if err != nil {
		printClientError(stderr, *coordinatorURL, err)
		return exitError
	}
	attempts, err := coordinator.Attempts(ctx, regressionID)
	if err != nil {
		printClientError(stderr, *coordinatorURL, err)
		return exitError
	}

	results := 0
	expired := 0
	for _, attempt := range attempts {
		switch attempt.Outcome {
		case api.AttemptCompleted:
			results++
		case api.AttemptExpired:
			expired++
		}
	}
	fmt.Fprintf(stdout, "regression %d: %d jobs, %d done, %d runs with a result, %d leases granted, %d of them expired\n",
		regressionID, len(jobs), status.Done, results, len(attempts), expired)

	problems := verify.ExactlyOnce(status, jobs, attempts)
	for _, problem := range problems {
		fmt.Fprintf(stdout, "PROBLEM: %s\n", problem)
	}
	if len(problems) > 0 {
		return exitFailed
	}
	if status.Finished {
		fmt.Fprintln(stdout, "ok: every job is done, and every run of every job has exactly one result")
	} else {
		fmt.Fprintln(stdout, "ok so far: no run of a job has more than one result; the regression is still running")
	}
	return exitOK
}
