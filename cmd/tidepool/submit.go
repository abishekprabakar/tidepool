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
	positional, err := parseInterleaved(flags, args)
	if err != nil {
		return exitError
	}
	if len(positional) != 1 {
		fmt.Fprintln(stderr, "usage: tidepool submit FILE [--wait] [--coordinator URL]")
		return exitError
	}

	spec, err := api.LoadSpecFile(positional[0])
	if err != nil {
		fmt.Fprintf(stderr, "tidepool: %v\n", err)
		return exitError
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
	return exitCodeForStatus(status)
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
				fmt.Fprintf(stdout, "  %6.1fs  done %d/%d  running %d  queued %d  failed %d\n",
					status.ElapsedSeconds, status.Done, status.Jobs, status.Leased, status.Queued,
					status.Failed+status.Errors)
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

// exitCodeForStatus is 0 only when every job has passed.
func exitCodeForStatus(status api.RegressionStatus) int {
	if status.Finished && status.Passed == status.Jobs {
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
	fmt.Fprintf(stdout, "  results         %d passed, %d failed, %d errors\n",
		status.Passed, status.Failed, status.Errors)
	fmt.Fprintf(stdout, "  expired leases  %d (a worker stopped responding and its job was requeued)\n",
		status.ExpiredLeases)
	fmt.Fprintf(stdout, "  build retries   %d (a model compile run failed and was run again)\n",
		status.BuildRetries)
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
		fmt.Fprintf(stdout, "job %-6d %-13s seed=%-6d %-7s attempts=%d", job.ID, job.Test, job.Seed, verdict, job.Attempts)
		if job.WorkerID != "" {
			fmt.Fprintf(stdout, " worker=%s", job.WorkerID)
		}
		fmt.Fprintln(stdout)
		if didNotPass {
			fmt.Fprintf(stdout, "           %s: %s\n", job.FailureKind, job.FailureMessage)
		}
	}
	if listed == 0 {
		fmt.Fprintln(stdout, "no jobs to list: nothing has failed")
	}
}

// ------------------------------------------------------------ log

func runLog(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := flag.NewFlagSet("tidepool log", flag.ContinueOnError)
	flags.SetOutput(stderr)
	coordinatorURL := addCoordinatorFlag(flags)
	positional, err := parseInterleaved(flags, args)
	if err != nil {
		return exitError
	}
	jobID, ok := parseID(positional)
	if !ok {
		fmt.Fprintln(stderr, "usage: tidepool log JOB-ID [--coordinator URL]")
		return exitError
	}

	log, err := client.New(*coordinatorURL).JobLog(ctx, jobID)
	if errors.Is(err, api.ErrNotFound) {
		fmt.Fprintf(stderr, "tidepool: job %d does not exist or has no result yet\n", jobID)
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
	fmt.Fprintf(stdout, "regression %d: %d jobs, %d done, %d results, %d leases granted, %d of them expired\n",
		regressionID, len(jobs), status.Done, results, len(attempts), expired)

	problems := verify.ExactlyOnce(status, jobs, attempts)
	for _, problem := range problems {
		fmt.Fprintf(stdout, "PROBLEM: %s\n", problem)
	}
	if len(problems) > 0 {
		return exitFailed
	}
	if status.Finished {
		fmt.Fprintln(stdout, "ok: every job is done and has exactly one result")
	} else {
		fmt.Fprintln(stdout, "ok so far: no job has more than one result; the regression is still running")
	}
	return exitOK
}
