// Command tidepool is the command-line entry point for the regression runner.
//
// So far it provides the test harness:
//
//	tidepool harness list
//	tidepool harness build
//	tidepool harness run   --test rand_mix --seed 42
//	tidepool harness sweep --seeds 20
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// Process exit codes.
const (
	exitOK     = 0 // success; for "harness run", the test passed
	exitFailed = 1 // a test failed
	exitError  = 2 // the command could not be carried out
)

const usageText = `usage: tidepool <command> [arguments]

commands:
  harness list     list testbenches and tests
  harness build    compile the simulation models
  harness run      run one test with one seed
  harness sweep    run several tests over a range of seeds, one after another
  help             show this text

Run "tidepool harness <subcommand> -h" for the flags of a subcommand.
`

func main() {
	// Cancel the context on Ctrl-C or SIGTERM so a running simulator is
	// stopped and its temporary files are cleaned up.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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
