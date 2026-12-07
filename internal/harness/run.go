package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Status values of a finished run.
const (
	StatusPass = "pass"
	StatusFail = "fail"
	// StatusError means the run says nothing about the design, because the
	// simulation never started: the model could not be built.
	StatusError = "error"
)

// Failure kinds the harness itself assigns. Other kinds come from the
// testbench's TB_RESULT line and use the fault-kind names in faults.go.
const (
	FailureSimCrash    = "sim_crash"    // the simulator was killed by a signal
	FailureWallTimeout = "wall_timeout" // the wall-clock limit expired
	FailureOutputLimit = "output_limit" // the simulator printed more than a log may hold
	FailureUnknown     = "unknown"      // failed without saying why
	FailureBuildFailed = "build_failed" // the model could not be compiled
)

// maxSimulatorOutputBytes bounds what one run may print. A testbench that
// prints in a loop would otherwise fill the worker's disk long before the
// wall-clock limit ends the run. A normal log is a few hundred bytes, and the
// coordinator keeps at most 256 KiB of any log.
const maxSimulatorOutputBytes = 16 << 20

// simulatorWaitDelay is how long to wait for the simulator's output to end
// after the simulator itself was killed.
const simulatorWaitDelay = 5 * time.Second

var errOutputLimit = errors.New("output limit reached")

// limitedWriter passes the simulator's output on to the log file until the
// limit is reached. The write that would cross the limit is cut short,
// onLimit is called once, and every later write fails.
//
// exec.Cmd calls Write from one goroutine, and that goroutine has ended by
// the time Cmd.Run returns, so the fields need no lock.
type limitedWriter struct {
	file      *os.File
	remaining int64
	exceeded  bool
	onLimit   func()
}

func (w *limitedWriter) Write(data []byte) (int, error) {
	if w.exceeded {
		return 0, errOutputLimit
	}
	if int64(len(data)) <= w.remaining {
		written, err := w.file.Write(data)
		w.remaining -= int64(written)
		return written, err
	}
	// Keep what still fits, then stop.
	written, _ := w.file.Write(data[:w.remaining])
	w.remaining = 0
	w.exceeded = true
	w.onLimit()
	return written, errOutputLimit
}

// Exit codes of a testbench binary. They mirror tb/common/tb_util.h.
const (
	exitPass       = 0
	exitTestFailed = 1
	exitUsage      = 2
)

// buildLogTailLines is how many trailing lines of a failed compile log are
// copied into the job's log.
const buildLogTailLines = 40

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

	Status         string `json:"status"`                    // "pass", "fail" or "error"
	FailureKind    string `json:"failure_kind,omitempty"`    // what was observed, e.g. "cpu_trap"
	FailureMessage string `json:"failure_message,omitempty"` // first "%Error" line of the log

	ExitCode int    `json:"exit_code"`        // -1 if the simulator was killed by a signal
	Signal   string `json:"signal,omitempty"` // e.g. "killed"

	Cycles      uint64  `json:"cycles"`       // simulated clock cycles, from the testbench
	WallSeconds float64 `json:"wall_seconds"` // time spent running the simulator
	LogPath     string  `json:"log_path"`
	// OutputHash is the SHA-256 of what the testbench printed. Two runs of
	// the same job give the same value; see hashTestbenchOutput.
	OutputHash string `json:"output_hash,omitempty"`

	ModelFingerprint string `json:"model_fingerprint"`
	// ModelReused is true when the model already existed, so this run did
	// not compile anything.
	ModelReused bool `json:"model_reused"`
	// BuildSeconds is the time this run spent compiling the model.
	BuildSeconds float64 `json:"build_seconds"`
	// BuildWaitSeconds is the time this run spent waiting while another
	// process compiled the model.
	BuildWaitSeconds float64 `json:"build_wait_seconds"`
	// BuildRetries counts compile runs that failed and were run again while
	// building the model for this run. It is recorded so that an unreliable
	// compile step shows up in the results instead of being hidden by the
	// retry. Only the run that did the compiling reports it.
	BuildRetries int `json:"build_retries"`

	// Fault is the ground truth about fault injection for this run. The log
	// does not mention it; triage only ever sees what a real failure would
	// show.
	Fault FaultDecision `json:"fault"`
}

// Run builds the model if necessary and runs one test on it.
//
// A test that fails is reported through Result.Status with a nil error, and
// so is a model that cannot be built (status "error"). A non-nil error means
// the run could not be carried out at all: unknown test, simulator binary
// that will not start, or a cancelled context.
func (r *Runner) Run(ctx context.Context, request RunRequest) (Result, error) {
	tb, test, err := r.Manifest.FindTest(request.Test)
	if err != nil {
		return Result{}, err
	}
	if request.LogPath == "" {
		return Result{}, errors.New("run request has no log path")
	}

	result := Result{
		Test:        test.Name,
		Testbench:   tb.Name,
		Seed:        request.Seed,
		CycleBudget: test.CycleBudget,
		LogPath:     request.LogPath,
	}
	if request.CycleBudget != 0 {
		result.CycleBudget = request.CycleBudget
	}
	if request.Faults != nil {
		result.Fault, err = request.Faults.Decide(tb, test.Name, request.Seed, r.RandomFloat)
		if err != nil {
			return Result{}, err
		}
	}

	if err := os.MkdirAll(filepath.Dir(request.LogPath), 0o755); err != nil {
		return Result{}, fmt.Errorf("create log directory: %w", err)
	}
	logFile, err := os.Create(request.LogPath)
	if err != nil {
		return Result{}, fmt.Errorf("create log: %w", err)
	}
	defer logFile.Close()

	fmt.Fprintf(logFile, "[harness] test=%s seed=%d testbench=%s\n", test.Name, request.Seed, tb.Name)
	fmt.Fprintf(logFile, "[harness] simulator: %s\n", r.Builder.SimulatorVersion())
	fmt.Fprintf(logFile, "[harness] started %s\n", time.Now().UTC().Format(time.RFC3339))

	model, err := r.Builder.EnsureBuilt(ctx, tb)
	if err != nil {
		var buildErr *BuildError
		if !errors.As(err, &buildErr) {
			return Result{}, err
		}
		recordBuildFailure(&result, logFile, buildErr)
		return finishLog(result, logFile)
	}
	recordModel(&result, logFile, model)

	if err := simulate(ctx, tb, model, &result, logFile); err != nil {
		return Result{}, err
	}
	return finishLog(result, logFile)
}

// recordModel copies what the build step reported into the result and the
// log. A compile run that failed and was retried is written down in both
// places, so the retry does not hide it.
func recordModel(result *Result, logFile *os.File, model Model) {
	result.ModelFingerprint = model.Fingerprint
	result.ModelReused = model.Reused
	result.BuildSeconds = model.BuildSeconds
	result.BuildWaitSeconds = model.WaitSeconds
	result.BuildRetries = model.BuildRetries()

	switch {
	case !model.Reused:
		fmt.Fprintf(logFile, "[harness] model=%s built in %.1fs, compile runs: %d\n",
			model.Fingerprint[:16], model.BuildSeconds, model.BuildAttempts)
	case model.WaitSeconds > 0:
		fmt.Fprintf(logFile, "[harness] model=%s built by another process, waited %.1fs\n",
			model.Fingerprint[:16], model.WaitSeconds)
	default:
		fmt.Fprintf(logFile, "[harness] model=%s already built\n", model.Fingerprint[:16])
	}
	quoteFailedBuildLogs(logFile, model.FailedBuildLogs, model.BuildAttempts)
}

// recordBuildFailure turns a failed build into an error result.
func recordBuildFailure(result *Result, logFile *os.File, buildErr *BuildError) {
	result.Status = StatusError
	result.FailureKind = FailureBuildFailed
	result.BuildRetries = buildErr.Retries()

	quoteFailedBuildLogs(logFile, buildErr.FailedLogs, buildErr.Attempts)

	// Prefer the compiler's own error line as the reason: it names the file
	// and line, which is what groups build failures usefully in triage.
	reason := firstLine(buildErr.Err.Error())
	if len(buildErr.FailedLogs) > 0 {
		lastLog := buildErr.FailedLogs[len(buildErr.FailedLogs)-1]
		compilerError := firstErrorLine(lastLines(lastLog, buildLogTailLines))
		if compilerError != "" {
			reason = compilerError
		}
	}
	when := fmt.Sprintf("after %d compile runs", buildErr.Attempts)
	if buildErr.Attempts == 0 {
		when = "before compiling"
	}
	result.FailureMessage = fmt.Sprintf("%s: [harness] model build failed for testbench %s %s: %s",
		errorPrefix, buildErr.Testbench, when, reason)
	fmt.Fprintln(logFile, result.FailureMessage)
}

// quoteFailedBuildLogs copies the end of each failed compile log into the
// job's log. Every line gets a prefix, so an error line from the compiler is
// not mistaken for an error of this run.
func quoteFailedBuildLogs(logFile *os.File, failedLogs []string, attempts int) {
	for index, path := range failedLogs {
		fmt.Fprintf(logFile, "[harness] compile run %d of %d failed; the end of its log:\n", index+1, attempts)
		tail := lastLines(path, buildLogTailLines)
		for _, line := range strings.Split(tail, "\n") {
			fmt.Fprintf(logFile, "[harness]   | %s\n", line)
		}
	}
}

// simulate runs the simulator binary for one test and fills in the outcome
// fields of result.
func simulate(ctx context.Context, tb Testbench, model Model, result *Result, logFile *os.File) error {
	args := []string{
		"--test", result.Test,
		"--seed", strconv.FormatUint(result.Seed, 10),
		"--cycle-budget", strconv.FormatUint(result.CycleBudget, 10),
	}
	if result.Fault.Fired {
		args = append(args, "--inject", result.Fault.Kind)
	}

	// The wall-clock limit catches anything the testbench's own cycle
	// watchdog cannot, such as a simulator stuck inside a single cycle.
	timeout := time.Duration(tb.TimeoutSeconds) * time.Second
	runContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// The simulator's output goes to the log through a writer that stops at
	// a limit and then ends the run.
	output := &limitedWriter{file: logFile, remaining: maxSimulatorOutputBytes, onLimit: cancel}
	command := exec.CommandContext(runContext, model.Binary, args...)
	command.Stdout = output
	command.Stderr = output
	command.WaitDelay = simulatorWaitDelay

	started := time.Now()
	runErr := command.Run()
	result.WallSeconds = time.Since(started).Seconds()
	outputLimitExceeded := output.exceeded

	// If the caller cancelled, the simulator was killed on purpose and there
	// is no meaningful result.
	if ctx.Err() != nil {
		return fmt.Errorf("run of %s seed %d cancelled: %w", result.Test, result.Seed, ctx.Err())
	}

	wallTimedOut := errors.Is(runContext.Err(), context.DeadlineExceeded)
	exitCode, signalName, err := exitStatus(runErr)
	// A simulator that ran into the output limit was stopped on purpose,
	// however exec reports the way it ended.
	if err != nil && !outputLimitExceeded {
		return fmt.Errorf("start simulator %s: %w", model.Binary, err)
	}
	result.ExitCode = exitCode
	result.Signal = signalName

	// Failures the harness detects get a "%Error" line in the log, like
	// failures the testbench detects.
	outputLimitMessage := fmt.Sprintf("%s: [harness] output limit of %d bytes exceeded, simulator killed",
		errorPrefix, maxSimulatorOutputBytes)
	if wallTimedOut {
		fmt.Fprintf(logFile, "%s: [harness] wall-clock limit of %ds exceeded, simulator killed\n",
			errorPrefix, tb.TimeoutSeconds)
	} else if outputLimitExceeded {
		// The output may have been cut in the middle of a line.
		fmt.Fprintf(logFile, "\n%s\n", outputLimitMessage)
	} else if signalName != "" {
		fmt.Fprintf(logFile, "%s: [harness] simulator terminated by signal: %s, after %.3fs\n",
			errorPrefix, signalName, result.WallSeconds)
	}

	if err := logFile.Sync(); err != nil {
		return fmt.Errorf("flush log: %w", err)
	}
	logData, err := os.ReadFile(result.LogPath)
	if err != nil {
		return fmt.Errorf("read log back: %w", err)
	}
	logText := string(logData)
	summary := parseTBResult(logText)
	result.Cycles = summary.Cycles
	result.OutputHash = hashTestbenchOutput(logText)

	if exitCode == exitUsage && signalName == "" {
		return fmt.Errorf("testbench rejected the run of %s seed %d:\n%s",
			result.Test, result.Seed, lastLines(result.LogPath, 5))
	}

	// A pass needs two things that agree: exit code 0 and a TB_RESULT line
	// saying so. Anything else is a failure. This keeps a testbench that
	// exits early without checking anything from being recorded as a pass.
	passed := exitCode == exitPass && summary.Found && summary.Status == StatusPass
	if passed {
		result.Status = StatusPass
		return nil
	}

	result.Status = StatusFail
	result.FailureMessage = firstErrorLine(logText)
	switch {
	case wallTimedOut:
		result.FailureKind = FailureWallTimeout
	case outputLimitExceeded:
		// Whatever the flood contained, the limit is why the run ended.
		result.FailureKind = FailureOutputLimit
		result.FailureMessage = outputLimitMessage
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
	return nil
}

// finishLog writes the log's last line and closes the file.
func finishLog(result Result, logFile *os.File) (Result, error) {
	fmt.Fprintf(logFile, "[harness] finished %s status=%s exit_code=%d wall=%.3fs\n",
		time.Now().UTC().Format(time.RFC3339), result.Status, result.ExitCode, result.WallSeconds)
	if err := logFile.Close(); err != nil {
		return Result{}, fmt.Errorf("close log: %w", err)
	}
	return result, nil
}

// firstLine returns text up to its first line break.
func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	return line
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
