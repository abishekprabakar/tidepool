package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Builder compiles testbenches into simulation binaries and keeps them in a
// build directory, one sub-directory per model fingerprint.
type Builder struct {
	root             string // absolute repository root; manifest paths are relative to it
	buildDir         string // absolute directory for compiled models
	verilator        string // Verilator executable
	simulatorVersion string
	// buildTimeout is how long one compile run may take.
	buildTimeout time.Duration
}

// defaultBuildTimeout is the limit on one compile run. The models in this
// repository compile in seconds. The limit is for a compiler that hangs: it
// would hold the model's lock for ever, and with it every worker that waits
// for that model, while their heartbeats keep the leases alive.
const defaultBuildTimeout = 10 * time.Minute

// Model is a compiled testbench.
type Model struct {
	Testbench        string `json:"testbench"`
	Fingerprint      string `json:"fingerprint"`
	SimulatorVersion string `json:"simulator_version"`
	Binary           string `json:"binary"`

	// Reused is true when this call found the model already built.
	Reused bool `json:"reused"`
	// BuildSeconds is the time this call spent compiling; 0 when reused.
	BuildSeconds float64 `json:"build_seconds"`
	// WaitSeconds is the time this call spent waiting for another process
	// that was compiling the same model.
	WaitSeconds float64 `json:"wait_seconds"`
	// BuildAttempts is the number of compile runs this call made; 0 when
	// reused, 1 normally, more when a compile run failed and was retried.
	BuildAttempts int `json:"build_attempts"`
	// FailedBuildLogs are the kept logs of compile runs that failed before
	// the one that succeeded.
	FailedBuildLogs []string `json:"failed_build_logs,omitempty"`
}

// BuildRetries returns how many compile runs failed before the model was
// built. It is 0 for a normal build and for a reused model.
func (m Model) BuildRetries() int {
	if m.BuildAttempts <= 1 {
		return 0
	}
	return m.BuildAttempts - 1
}

// BuildError reports that a model could not be built. Runner.Run turns it
// into an error result, so that a broken build is recorded for every job it
// affects instead of stopping the worker.
type BuildError struct {
	Testbench string
	// Attempts is the number of compile runs made; 0 if the build failed
	// before compiling anything.
	Attempts int
	// FailedLogs are the kept logs of the failed compile runs.
	FailedLogs []string
	Err        error
}

func (e *BuildError) Error() string {
	text := fmt.Sprintf("build testbench %q failed: %v", e.Testbench, e.Err)
	if e.Attempts > 1 {
		text = fmt.Sprintf("build testbench %q failed after %d attempts: %v", e.Testbench, e.Attempts, e.Err)
	}
	if len(e.FailedLogs) > 0 {
		text += " (full logs: " + strings.Join(e.FailedLogs, ", ") + ")"
	}
	return text
}

func (e *BuildError) Unwrap() error {
	return e.Err
}

// Retries returns how many compile runs were made after the first one.
func (e *BuildError) Retries() int {
	if e.Attempts <= 1 {
		return 0
	}
	return e.Attempts - 1
}

// modelRecord is written next to each binary as model.json, for debugging.
type modelRecord struct {
	Testbench        string      `json:"testbench"`
	Fingerprint      string      `json:"fingerprint"`
	SimulatorVersion string      `json:"simulator_version"`
	BuiltAt          string      `json:"built_at"`
	BuildSeconds     float64     `json:"build_seconds"`
	Inputs           []InputHash `json:"inputs"`
}

// NewBuilder checks that Verilator can be run and records its version.
func NewBuilder(ctx context.Context, root string, buildDir string) (*Builder, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve root: %w", err)
	}
	absBuildDir, err := filepath.Abs(buildDir)
	if err != nil {
		return nil, fmt.Errorf("resolve build directory: %w", err)
	}

	builder := &Builder{root: absRoot, buildDir: absBuildDir, verilator: "verilator", buildTimeout: defaultBuildTimeout}
	version, err := builder.querySimulatorVersion(ctx)
	if err != nil {
		return nil, err
	}
	builder.simulatorVersion = version
	return builder, nil
}

// SimulatorVersion returns the output of "verilator --version".
func (b *Builder) SimulatorVersion() string {
	return b.simulatorVersion
}

// Root returns the absolute repository root.
func (b *Builder) Root() string {
	return b.root
}

func (b *Builder) querySimulatorVersion(ctx context.Context) (string, error) {
	output, err := exec.CommandContext(ctx, b.verilator, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("run %s --version: %w", b.verilator, err)
	}
	version := strings.TrimSpace(string(output))
	if version == "" {
		return "", fmt.Errorf("%s --version printed nothing", b.verilator)
	}
	return version, nil
}

// buildAttempts is how many times EnsureBuilt runs the compile step before
// giving up. The second attempt exists because the compile step is not
// perfectly reliable: during development one build in roughly 300 failed in
// the archive step of Verilator's generated makefile (on macOS, GNU Make
// 3.81, with parallel jobs) and succeeded when run again unchanged. A retry
// cannot produce a wrong model. Every attempt starts in an empty directory,
// and a model is only kept if Verilator exited cleanly and the dependency
// check passed.
const buildAttempts = 2

// EnsureBuilt returns the compiled model for a testbench, building it first
// if no model with the current fingerprint exists.
//
// A model is built in a temporary directory and moved into place with one
// rename, so a model directory is either absent or complete. A lock file per
// model makes sure only one process compiles it; the others wait and then use
// the finished copy. That matters when several workers share a build
// directory and all start with the same job.
//
// A failed build is returned as a *BuildError.
func (b *Builder) EnsureBuilt(ctx context.Context, tb Testbench) (Model, error) {
	fingerprint, err := ModelFingerprint(b.root, tb, b.simulatorVersion)
	if err != nil {
		return Model{}, &BuildError{Testbench: tb.Name, Err: fmt.Errorf("fingerprint inputs: %w", err)}
	}

	modelsDir := filepath.Join(b.buildDir, "models")
	modelName := tb.Name + "-" + fingerprint[:16]
	modelDir := filepath.Join(modelsDir, modelName)

	model := Model{
		Testbench:        tb.Name,
		Fingerprint:      fingerprint,
		SimulatorVersion: b.simulatorVersion,
		Binary:           filepath.Join(modelDir, "V"+tb.TopModule),
	}
	if fileExists(model.Binary) {
		model.Reused = true
		return model, nil
	}
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		return Model{}, &BuildError{Testbench: tb.Name, Err: fmt.Errorf("create models directory: %w", err)}
	}

	waitStarted := time.Now()
	unlock, err := lockFile(ctx, filepath.Join(modelsDir, modelName+".lock"))
	if err != nil {
		if ctx.Err() != nil {
			return Model{}, ctx.Err()
		}
		return Model{}, &BuildError{Testbench: tb.Name, Err: fmt.Errorf("lock model: %w", err)}
	}
	defer unlock()

	// Another process may have finished the build while this one waited.
	if fileExists(model.Binary) {
		model.Reused = true
		model.WaitSeconds = time.Since(waitStarted).Seconds()
		return model, nil
	}
	return b.compile(ctx, tb, model, modelsDir, modelName)
}

// compile runs the compile step, up to buildAttempts times, and moves the
// result into place. The caller holds the model's lock.
func (b *Builder) compile(ctx context.Context, tb Testbench, model Model, modelsDir string, modelName string) (Model, error) {
	modelDir := filepath.Dir(model.Binary)
	binaryName := filepath.Base(model.Binary)

	started := time.Now()
	var compileErr error
	for attempt := 1; attempt <= buildAttempts; attempt++ {
		model.BuildAttempts = attempt

		tempDir, err := os.MkdirTemp(modelsDir, ".building-"+modelName+"-")
		if err != nil {
			return Model{}, &BuildError{
				Testbench:  tb.Name,
				Attempts:   attempt - 1,
				FailedLogs: model.FailedBuildLogs,
				Err:        fmt.Errorf("create temporary build directory: %w", err),
			}
		}
		compileErr = b.runVerilator(ctx, tb, tempDir, binaryName)
		if compileErr != nil {
			// Keep the log of the failed attempt, then try again unless the
			// caller has given up.
			failedLog := filepath.Join(modelsDir, fmt.Sprintf("%s.build-failed-%d.log", modelName, attempt))
			if copyFile(filepath.Join(tempDir, "build.log"), failedLog) == nil {
				model.FailedBuildLogs = append(model.FailedBuildLogs, failedLog)
			}
			os.RemoveAll(tempDir)
			if ctx.Err() != nil {
				return Model{}, ctx.Err()
			}
			continue
		}

		model.BuildSeconds = time.Since(started).Seconds()
		err = b.finishBuild(tb, &model, tempDir, modelDir)
		// After a successful rename the temporary directory is gone and this
		// does nothing.
		os.RemoveAll(tempDir)
		if err != nil {
			return Model{}, &BuildError{
				Testbench:  tb.Name,
				Attempts:   attempt,
				FailedLogs: model.FailedBuildLogs,
				Err:        err,
			}
		}
		return model, nil
	}
	return Model{}, &BuildError{
		Testbench:  tb.Name,
		Attempts:   model.BuildAttempts,
		FailedLogs: model.FailedBuildLogs,
		Err:        compileErr,
	}
}

// finishBuild verifies a freshly compiled model and moves it into place.
// Failures here are not retried: they are caused by the manifest or the file
// system, not by the compile step.
func (b *Builder) finishBuild(tb Testbench, model *Model, tempDir string, modelDir string) error {
	if err := checkDeclaredInputs(b.root, b.buildDir, tempDir, tb.InputFiles()); err != nil {
		return err
	}
	// The fingerprint was taken before compiling. If a source file was
	// edited while the compiler ran, the model may be built from a mixture
	// of old and new files, and it would be stored under a fingerprint that
	// describes neither. Such a model is thrown away.
	fingerprintNow, err := ModelFingerprint(b.root, tb, b.simulatorVersion)
	if err != nil {
		return fmt.Errorf("fingerprint inputs after the build: %w", err)
	}
	if fingerprintNow != model.Fingerprint {
		return errors.New("an input file changed while the model was being built; the model was discarded")
	}
	if err := b.writeModelRecord(tb, *model, tempDir); err != nil {
		return err
	}
	if err := os.Rename(tempDir, modelDir); err != nil {
		// Losing a race against another builder is fine, as long as the
		// winner's binary is there.
		if fileExists(model.Binary) {
			model.Reused = true
			return nil
		}
		return fmt.Errorf("move model into place: %w", err)
	}
	return nil
}

// runVerilator translates the RTL to C++ and compiles it together with the
// testbench sources. Output goes to build.log in the model directory.
func (b *Builder) runVerilator(ctx context.Context, tb Testbench, modelDir string, binaryName string) error {
	// The C++ compiler needs the include directories as well as Verilator.
	cxxFlags := make([]string, 0, len(tb.CXXFlags)+len(tb.IncludeDirs))
	cxxFlags = append(cxxFlags, tb.CXXFlags...)
	for _, dir := range tb.IncludeDirs {
		cxxFlags = append(cxxFlags, "-I"+filepath.Join(b.root, dir))
	}

	args := []string{"--cc", "--exe", "--build", "-j", "0"}
	args = append(args, tb.VerilatorFlags...)
	args = append(args, "--top-module", tb.TopModule)
	for _, dir := range tb.IncludeDirs {
		args = append(args, "-I"+filepath.Join(b.root, dir))
	}
	args = append(args, "-CFLAGS", strings.Join(cxxFlags, " "))
	args = append(args, "--Mdir", modelDir, "-o", binaryName)
	for _, file := range tb.RTLFiles {
		args = append(args, filepath.Join(b.root, file))
	}
	for _, file := range tb.TBFiles {
		args = append(args, filepath.Join(b.root, file))
	}

	logPath := filepath.Join(modelDir, "build.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return fmt.Errorf("create build log: %w", err)
	}
	defer logFile.Close()

	buildContext, cancel := context.WithTimeout(ctx, b.buildTimeout)
	defer cancel()
	command := exec.CommandContext(buildContext, b.verilator, args...)
	command.Dir = modelDir
	command.Stdout = logFile
	command.Stderr = logFile
	// Verilator starts make, and make starts the compiler. Killing Verilator
	// alone would leave those running, so the compile step gets a process
	// group of its own and the whole group is killed.
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		return syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	}
	if err := command.Run(); err != nil {
		if errors.Is(buildContext.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("verilator did not finish within %s and was killed", b.buildTimeout)
		}
		return fmt.Errorf("verilator failed: %w\n%s", err, lastLines(logPath, 20))
	}
	if !fileExists(filepath.Join(modelDir, binaryName)) {
		return errors.New("verilator succeeded but produced no binary")
	}
	return nil
}

func (b *Builder) writeModelRecord(tb Testbench, model Model, modelDir string) error {
	inputs, err := HashInputFiles(b.root, tb.InputFiles())
	if err != nil {
		return err
	}
	record := modelRecord{
		Testbench:        model.Testbench,
		Fingerprint:      model.Fingerprint,
		SimulatorVersion: model.SimulatorVersion,
		BuiltAt:          time.Now().UTC().Format(time.RFC3339),
		BuildSeconds:     model.BuildSeconds,
		Inputs:           inputs,
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return fmt.Errorf("encode model record: %w", err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "model.json"), data, 0o644); err != nil {
		return fmt.Errorf("write model record: %w", err)
	}
	return nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return !info.IsDir()
}

func copyFile(source string, destination string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return os.WriteFile(destination, data, 0o644)
}

// lastLines returns up to count trailing lines of a text file, or an empty
// string if the file cannot be read.
func lastLines(path string, count int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > count {
		lines = lines[len(lines)-count:]
	}
	return strings.Join(lines, "\n")
}
