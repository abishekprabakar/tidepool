package harness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildRetriesCountsCompileRunsAfterTheFirst(t *testing.T) {
	cases := []struct {
		attempts int
		want     int
	}{
		{attempts: 0, want: 0}, // reused model
		{attempts: 1, want: 0}, // normal build
		{attempts: 2, want: 1}, // one failed compile run, then a good one
	}
	for _, testCase := range cases {
		model := Model{BuildAttempts: testCase.attempts}
		if got := model.BuildRetries(); got != testCase.want {
			t.Errorf("Model with %d compile runs: BuildRetries() = %d, want %d", testCase.attempts, got, testCase.want)
		}
		buildErr := &BuildError{Attempts: testCase.attempts, Err: errors.New("x")}
		if got := buildErr.Retries(); got != testCase.want {
			t.Errorf("BuildError with %d compile runs: Retries() = %d, want %d", testCase.attempts, got, testCase.want)
		}
	}
}

// A second caller must wait until the first releases the lock.
func TestLockFileExcludesASecondHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.lock")
	unlockFirst, err := lockFile(context.Background(), path)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}

	acquired := make(chan struct{})
	go func() {
		unlockSecond, err := lockFile(context.Background(), path)
		if err != nil {
			t.Errorf("second lock: %v", err)
			close(acquired)
			return
		}
		close(acquired)
		unlockSecond()
	}()

	select {
	case <-acquired:
		t.Fatal("second caller got the lock while the first still held it")
	case <-time.After(3 * lockPollInterval):
	}

	unlockFirst()
	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("second caller did not get the lock after it was released")
	}
}

func TestLockFileStopsWaitingWhenCancelled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.lock")
	unlock, err := lockFile(context.Background(), path)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*lockPollInterval)
	defer cancel()
	_, err = lockFile(ctx, path)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting for a held lock with an expiring context: got error %v, want deadline exceeded", err)
	}
}

// openTestLog creates a log file for functions that write to one.
func openTestLog(t *testing.T) *os.File {
	t.Helper()
	logFile, err := os.Create(filepath.Join(t.TempDir(), "job.log"))
	if err != nil {
		t.Fatalf("create log: %v", err)
	}
	t.Cleanup(func() { logFile.Close() })
	return logFile
}

func readTestLog(t *testing.T, logFile *os.File) string {
	t.Helper()
	data, err := os.ReadFile(logFile.Name())
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	return string(data)
}

func writeFailedBuildLog(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "failed.log")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write failed build log: %v", err)
	}
	return path
}

// A retried compile run must be visible in the result and in the log, and its
// error lines must not look like errors of the test itself.
func TestRetriedBuildIsRecordedInResultAndLog(t *testing.T) {
	failedLog := writeFailedBuildLog(t, "compiling\n%Error: archive step failed\n")
	model := Model{
		Fingerprint:     strings.Repeat("ab", 32),
		BuildSeconds:    4.2,
		BuildAttempts:   2,
		FailedBuildLogs: []string{failedLog},
	}
	logFile := openTestLog(t)
	var result Result
	recordModel(&result, logFile, model)

	if result.BuildRetries != 1 {
		t.Errorf("BuildRetries: got %d, want 1", result.BuildRetries)
	}
	if result.ModelReused {
		t.Error("ModelReused is true for a model this run compiled")
	}
	logText := readTestLog(t, logFile)
	if !strings.Contains(logText, "compile run 1 of 2 failed") {
		t.Errorf("log does not mention the failed compile run:\n%s", logText)
	}
	if !strings.Contains(logText, "archive step failed") {
		t.Errorf("log does not quote the failed compile log:\n%s", logText)
	}
	if message := firstErrorLine(logText); message != "" {
		t.Errorf("the quoted compile error is parsed as an error of this run: %q", message)
	}
}

func TestReusedModelReportsNoRetries(t *testing.T) {
	model := Model{Fingerprint: strings.Repeat("ab", 32), Reused: true}
	logFile := openTestLog(t)
	var result Result
	recordModel(&result, logFile, model)

	if result.BuildRetries != 0 || !result.ModelReused {
		t.Errorf("got BuildRetries=%d ModelReused=%t, want 0 and true", result.BuildRetries, result.ModelReused)
	}
}

// A model that cannot be built gives an error result whose message is the
// compiler's own error line when there is one.
func TestBuildFailureBecomesAnErrorResult(t *testing.T) {
	firstLog := writeFailedBuildLog(t, "make: *** [Vtop__ALL.a] Error 1\n")
	secondLog := writeFailedBuildLog(t, "%Error: rtl/top.v:12:5: syntax error, unexpected endmodule\n%Error: Exiting due to 1 error(s)\n")
	buildErr := &BuildError{
		Testbench:  "soc",
		Attempts:   2,
		FailedLogs: []string{firstLog, secondLog},
		Err:        errors.New("verilator failed: exit status 1\nlast lines"),
	}
	logFile := openTestLog(t)
	var result Result
	recordBuildFailure(&result, logFile, buildErr)

	if result.Status != StatusError || result.FailureKind != FailureBuildFailed {
		t.Errorf("got status=%q kind=%q, want error and build_failed", result.Status, result.FailureKind)
	}
	if result.BuildRetries != 1 {
		t.Errorf("BuildRetries: got %d, want 1", result.BuildRetries)
	}
	if !strings.Contains(result.FailureMessage, "rtl/top.v:12:5: syntax error") {
		t.Errorf("failure message does not carry the compiler's error: %q", result.FailureMessage)
	}
	if strings.Contains(result.FailureMessage, "\n") {
		t.Errorf("failure message spans several lines: %q", result.FailureMessage)
	}

	logText := readTestLog(t, logFile)
	if got := firstErrorLine(logText); got != result.FailureMessage {
		t.Errorf("first error line of the log is %q, want the failure message %q", got, result.FailureMessage)
	}
}

func TestBuildFailureBeforeCompilingHasAMessage(t *testing.T) {
	buildErr := &BuildError{Testbench: "soc", Err: errors.New("fingerprint inputs: open rtl/missing.v: no such file")}
	logFile := openTestLog(t)
	var result Result
	recordBuildFailure(&result, logFile, buildErr)

	if result.BuildRetries != 0 {
		t.Errorf("BuildRetries: got %d, want 0", result.BuildRetries)
	}
	if !strings.Contains(result.FailureMessage, "before compiling") || !strings.Contains(result.FailureMessage, "rtl/missing.v") {
		t.Errorf("failure message does not explain the problem: %q", result.FailureMessage)
	}
}

// A simulator that prints without end is stopped when its log reaches the
// limit, long before the wall-clock limit, and the run is a failure of its
// own kind.
func TestSimulatorThatFloodsItsLogIsStopped(t *testing.T) {
	dir := t.TempDir()
	// The stand-in for a simulator prints one line for ever. The line looks
	// like a testbench error, to show that the limit is still what the
	// failure is filed under.
	flooder := filepath.Join(dir, "flooder.sh")
	script := "#!/bin/sh\nexec yes '%Error: [soc_tb] the same line again and again'\n"
	if err := os.WriteFile(flooder, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "run.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()

	result := Result{Test: "rand_alu", Seed: 1, CycleBudget: 1000, LogPath: logPath}
	tb := Testbench{Name: "soc", TimeoutSeconds: 60}
	started := time.Now()
	err = simulate(context.Background(), tb, Model{Binary: flooder}, &result, logFile)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("simulate: %v", err)
	}

	if result.Status != StatusFail || result.FailureKind != FailureOutputLimit {
		t.Errorf("status %s kind %q, want fail and %q", result.Status, result.FailureKind, FailureOutputLimit)
	}
	if !strings.Contains(result.FailureMessage, "output limit") {
		t.Errorf("failure message does not mention the limit: %q", result.FailureMessage)
	}
	if elapsed > 30*time.Second {
		t.Errorf("the run took %v; the simulator was not stopped at the limit", elapsed)
	}
	info, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	// The simulator's output up to the limit, plus the harness's own line.
	if info.Size() < maxSimulatorOutputBytes || info.Size() > maxSimulatorOutputBytes+1024 {
		t.Errorf("the log is %d bytes; want the limit of %d and one more line", info.Size(), maxSimulatorOutputBytes)
	}
}

func TestLimitedWriterStopsAtTheLimit(t *testing.T) {
	logFile := openTestLog(t)
	limitReached := 0
	writer := &limitedWriter{file: logFile, remaining: 10, onLimit: func() { limitReached++ }}

	// Within the limit: passed on in full.
	written, err := writer.Write([]byte("12345"))
	if written != 5 || err != nil {
		t.Fatalf("first write: %d, %v", written, err)
	}
	// Across the limit: only what still fits is kept.
	written, err = writer.Write([]byte("67890abc"))
	if written != 5 || !errors.Is(err, errOutputLimit) {
		t.Errorf("write across the limit: %d, %v; want 5 and the limit error", written, err)
	}
	// After the limit: nothing more.
	written, err = writer.Write([]byte("more"))
	if written != 0 || !errors.Is(err, errOutputLimit) {
		t.Errorf("write after the limit: %d, %v; want 0 and the limit error", written, err)
	}
	if limitReached != 1 {
		t.Errorf("onLimit was called %d times, want once", limitReached)
	}
	if got := readTestLog(t, logFile); got != "1234567890" {
		t.Errorf("the file holds %q, want the first ten bytes", got)
	}
}
