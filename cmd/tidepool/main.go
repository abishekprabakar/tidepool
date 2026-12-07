// Command tidepool is the command-line entry point for the regression runner.
// One binary holds every role:
//
//	tidepool coordinator                    run the coordinator
//	tidepool worker                         run a worker
//	tidepool submit regress.yaml --wait     submit a regression
//	tidepool submit regress.yaml --no-cache run every job, ignoring the result cache
//	tidepool status 3 --failures            show a regression's progress
//	tidepool triage 3                       show its failures grouped by cause
//	tidepool tests                          show each test's flakiness rate
//	tidepool job 1042                       show a job's attempts and cache record
//	tidepool log 1042                       print a job's log
//	tidepool verify 3                       check that no job was lost or counted twice
//	tidepool harness run --test rand_mix    run one test directly, no coordinator
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// Process exit codes.
const (
	exitOK     = 0 // success; for "harness run" and "submit --wait", every test passed
	exitFailed = 1 // a test failed
	exitError  = 2 // the command could not be carried out
)

const usageText = `usage: tidepool <command> [arguments]

running a regression:
  submit FILE      submit a regression file to the coordinator
  status ID        show the progress and results of a regression
  triage ID        show a regression's failures grouped by cause
  tests            show how each test's jobs ended, and its flakiness rate
  job JOB          show one job: its attempts and what the result cache did
  log JOB          print the log of a finished job
  verify ID        check that no job of a regression was lost or counted twice

services:
  coordinator      accept regressions, lease jobs to workers, store results
  worker           take jobs from a coordinator and run them
  ping             check that the coordinator is up

the test harness, without a coordinator:
  harness list     list testbenches and tests
  harness build    compile the simulation models
  harness run      run one test with one seed
  harness sweep    run several tests over a range of seeds, one after another

Run "tidepool <command> -h" for the flags of a command.
`

func main() {
	// The first Ctrl-C or SIGTERM cancels the context, which asks the
	// command to stop cleanly. After that the signals get their default
	// behaviour back, so a second one ends the process at once.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usageText)
		return exitError
	}
	switch args[0] {
	case "submit":
		return runSubmit(ctx, args[1:], stdout, stderr)
	case "status":
		return runStatus(ctx, args[1:], stdout, stderr)
	case "triage":
		return runTriage(ctx, args[1:], stdout, stderr)
	case "tests":
		return runTests(ctx, args[1:], stdout, stderr)
	case "job":
		return runJob(ctx, args[1:], stdout, stderr)
	case "log":
		return runLog(ctx, args[1:], stdout, stderr)
	case "verify":
		return runVerify(ctx, args[1:], stdout, stderr)
	case "coordinator":
		return runCoordinator(ctx, args[1:], stderr)
	case "worker":
		return runWorker(ctx, args[1:], stderr)
	case "ping":
		return runPing(ctx, args[1:], stdout, stderr)
	case "harness":
		return runHarness(ctx, args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usageText)
		return exitOK
	default:
		fmt.Fprintf(stderr, "tidepool: unknown command %q\n\n%s", args[0], usageText)
		return exitError
	}
}

// parseInterleaved parses flags that may come before or after the positional
// arguments, as in "tidepool submit regress.yaml --wait". The standard flag
// package stops at the first positional argument, so parsing is restarted
// after each one. It returns the positional arguments in order.
func parseInterleaved(flags *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := flags.Parse(args); err != nil {
			return nil, err
		}
		if flags.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, flags.Arg(0))
		args = flags.Args()[1:]
	}
}
