package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// Status values of a finished run.
const (
	StatusPass = "pass"
	StatusFail = "fail"
)

// Failure kinds the harness itself assigns. Other kinds come from the
// testbench's TB_RESULT line and use the fault-kind names in faults.go.
const (
	FailureSimCrash    = "sim_crash"    // the simulator was killed by a signal
	FailureWallTimeout = "wall_timeout" // the wall-clock limit expired
	FailureUnknown     = "unknown"      // failed without saying why
)

// Exit codes of a testbench binary. They mirror tb/common/tb_util.h.
const (
	exitPass       = 0
	exitTestFailed = 1
	exitUsage      = 2
)

// Runner runs single tests.
type Runner struct {
	Manifest *Manifest
	Builder  *Builder

	// RandomFloat decides whether a flaky fault fires. It is a field so
	// tests can replace it; NewRunner sets it to CryptoRandomFloat.
	RandomFloat func() float64
}

// NewRunner returns a Runner that uses real randomness for flaky faults.
func NewRunner(manifest *Manifest, builder *Builder) *Runner {
	return &Runner{Manifest: manifest, Builder: builder, RandomFloat: CryptoRandomFloat}
}

// RunRequest describes one test run.
type RunRequest struct {
	Test string
	Seed uint64

	// CycleBudget overrides the manifest's budget for the test when non-zero.
	CycleBudget uint64

	// Faults enables fault injection when non-nil.
	Faults *FaultConfig

	// LogPath is where the run's log is written. Its directory is created
	// if needed.
	LogPath string
}

// Result is the outcome of one test run.
type Result struct {
	Test        string `json:"test"`
	Testbench   string `json:"testbench"`
	Seed        uint64 `json:"seed"`
	CycleBudget uint64 `json:"cycle_budget"`

	Status         string `json:"status"`                    // "pass" or "fail"
	FailureKind    string `json:"failure_kind,omitempty"`    // what was observed, e.g. "cpu_trap"
	FailureMessage string `json:"failure_message,omitempty"` // first "%Error" line of the log

	ExitCode int    `json:"exit_code"`        // -1 if the simulator was killed by a signal
	Signal   string `json:"signal,omitempty"` // e.g. "killed"

	Cycles      uint64  `json:"cycles"`       // simulated clock cycles, from the testbench
	WallSeconds float64 `json:"wall_seconds"` // time spent running the simulator
	LogPath     string  `json:"log_path"`

	ModelFingerprint string  `json:"model_fingerprint"`
	ModelReused      bool    `json:"model_reused"`
	BuildSeconds     float64 `json:"build_seconds"`

	// Fault is the ground truth about fault injection for this run. The log
	// does not mention it; triage only ever sees what a real failure would
	// show.
	Fault FaultDecision `json:"fault"`
}

// Run builds the model if necessary and runs one test on it.
//
// A test that fails is reported through Result.Status with a nil error. A
// non-nil error means the run could not be carried out at all: unknown test,
// build failure, simulator binary that will not start, or a cancelled context.
func (r *Runner) Run(ctx context.Context, request RunRequest) (Result, error) {
	tb, test, err := r.Manifest.FindTest(request.Test)
	if err != nil {
		return Result{}, err
	}
	if request.LogPath == "" {
		return Result{}, errors.New("run request has no log path")
	}

	model, err := r.Builder.EnsureBuilt(ctx, tb)
	if err != nil {
		return Result{}, err
	}

	cycleBudget := test.CycleBudget
	if request.CycleBudget != 0 {
		cycleBudget = request.CycleBudget
	}

	var fault FaultDecision
	if request.Faults != nil {
		fault, err = request.Faults.Decide(tb, test.Name, request.Seed, r.RandomFloat)
		if err != nil {
			return Result{}, err
		}
	}

	result := Result{
		Test:             test.Name,
		Testbench:        tb.Name,
		Seed:             request.Seed,
		CycleBudget:      cycleBudget,
		LogPath:          request.LogPath,
		ModelFingerprint: model.Fingerprint,
		ModelReused:      model.Reused,
		BuildSeconds:     model.BuildSeconds,
		Fault:            fault,
	}

	args := []string{
		"--test", test.Name,
		"--seed", strconv.FormatUint(request.Seed, 10),
		"--cycle-budget", strconv.FormatUint(cycleBudget, 10),
	}
	if fault.Fired {
		args = append(args, "--inject", fault.Kind)
	}

	if err := os.MkdirAll(filepath.Dir(request.LogPath), 0o755); err != nil {
		return Result{}, fmt.Errorf("create log directory: %w", err)
	}
	logFile, err := os.Create(request.LogPath)
	if err != nil {
		return Result{}, fmt.Errorf("create log: %w", err)
	}
	defer logFile.Close()

	fmt.Fprintf(logFile, "[harness] test=%s seed=%d testbench=%s model=%s\n",
		test.Name, request.Seed, tb.Name, model.Fingerprint[:16])
	fmt.Fprintf(logFile, "[harness] simulator: %s\n", model.SimulatorVersion)
	fmt.Fprintf(logFile, "[harness] started %s\n", time.Now().UTC().Format(time.RFC3339))

	// The wall-clock limit catches anything the testbench's own cycle
	// watchdog cannot, such as a simulator stuck inside a single cycle.
	timeout := time.Duration(tb.TimeoutSeconds) * time.Second
	runContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	command := exec.CommandContext(runContext, model.Binary, args...)
	command.Stdout = logFile
	command.Stderr = logFile

	started := time.Now()
	runErr := command.Run()
	result.WallSeconds = time.Since(started).Seconds()

	// If the caller cancelled, the simulator was killed on purpose and there
	// is no meaningful result.
	if ctx.Err() != nil {
		return Result{}, fmt.Errorf("run of %s seed %d cancelled: %w", test.Name, request.Seed, ctx.Err())
	}

	wallTimedOut := errors.Is(runContext.Err(), context.DeadlineExceeded)
	exitCode, signalName, err := exitStatus(runErr)
	if err != nil {
		return Result{}, fmt.Errorf("start simulator %s: %w", model.Binary, err)
	}
	result.ExitCode = exitCode
	result.Signal = signalName

	// Failures the harness detects get a "%Error" line in the log, like
	// failures the testbench detects.
	if wallTimedOut {
		fmt.Fprintf(logFile, "%s: [harness] wall-clock limit of %ds exceeded, simulator killed\n",
			errorPrefix, tb.TimeoutSeconds)
	} else if signalName != "" {
		fmt.Fprintf(logFile, "%s: [harness] simulator terminated by signal: %s, after %.3fs\n",
			errorPrefix, signalName, result.WallSeconds)
	}

	if err := logFile.Sync(); err != nil {
		return Result{}, fmt.Errorf("flush log: %w", err)
	}
	logData, err := os.ReadFile(request.LogPath)
	if err != nil {
		return Result{}, fmt.Errorf("read log back: %w", err)
	}
	logText := string(logData)
	summary := parseTBResult(logText)
	result.Cycles = summary.Cycles

	if exitCode == exitUsage && signalName == "" {
		return Result{}, fmt.Errorf("testbench rejected the run of %s seed %d:\n%s",
			test.Name, request.Seed, lastLines(request.LogPath, 5))
	}

	// A pass needs two things that agree: exit code 0 and a TB_RESULT line
	// saying so. Anything else is a failure. This keeps a testbench that
	// exits early without checking anything from being recorded as a pass.
	passed := exitCode == exitPass && summary.Found && summary.Status == StatusPass
	if passed {
		result.Status = StatusPass
	} else {
		result.Status = StatusFail
		result.FailureMessage = firstErrorLine(logText)
		switch {
		case wallTimedOut:
			result.FailureKind = FailureWallTimeout
		case signalName != "":
			result.FailureKind = FailureSimCrash
		case summary.Reason != "":
			result.FailureKind = summary.Reason
		default:
			result.FailureKind = FailureUnknown
		}
		if result.FailureMessage == "" {
			result.FailureMessage = fmt.Sprintf("%s: [harness] simulator exited with code %d without an error message",
				errorPrefix, exitCode)
			fmt.Fprintln(logFile, result.FailureMessage)
		}
	}

	fmt.Fprintf(logFile, "[harness] finished %s status=%s exit_code=%d wall=%.3fs\n",
		time.Now().UTC().Format(time.RFC3339), result.Status, exitCode, result.WallSeconds)
	if err := logFile.Close(); err != nil {
		return Result{}, fmt.Errorf("close log: %w", err)
	}
	return result, nil
}

// exitStatus turns the error from exec.Cmd.Run into an exit code and, if the
// process was killed by a signal, the signal's name. The returned error is
// non-nil only when the process could not be started or waited for.
func exitStatus(runErr error) (exitCode int, signalName string, err error) {
	if runErr == nil {
		return 0, "", nil
	}
	var exitErr *exec.ExitError
	if !errors.As(runErr, &exitErr) {
		return 0, "", runErr
	}
	waitStatus, ok := exitErr.Sys().(syscall.WaitStatus)
	if ok && waitStatus.Signaled() {
		return -1, waitStatus.Signal().String(), nil
	}
	return exitErr.ExitCode(), "", nil
}
