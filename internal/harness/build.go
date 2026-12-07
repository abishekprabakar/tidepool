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
	"time"
)

// Builder compiles testbenches into simulation binaries and keeps them in a
// build directory, one sub-directory per model fingerprint.
type Builder struct {
	root             string // absolute repository root; manifest paths are relative to it
	buildDir         string // absolute directory for compiled models
	verilator        string // Verilator executable
	simulatorVersion string
}

// Model is a compiled testbench.
type Model struct {
	Testbench        string  `json:"testbench"`
	Fingerprint      string  `json:"fingerprint"`
	SimulatorVersion string  `json:"simulator_version"`
	Binary           string  `json:"binary"`
	Reused           bool    `json:"reused"` // true when an earlier build was found
	BuildSeconds     float64 `json:"build_seconds"`
	BuildAttempts    int     `json:"build_attempts"` // compile runs needed; 0 when reused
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

	builder := &Builder{root: absRoot, buildDir: absBuildDir, verilator: "verilator"}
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
// rename, so a model directory is either absent or complete. Two processes
// that build the same model at the same time both succeed: one rename wins
// and the other process uses the winner's copy.
func (b *Builder) EnsureBuilt(ctx context.Context, tb Testbench) (Model, error) {
	fingerprint, err := ModelFingerprint(b.root, tb, b.simulatorVersion)
	if err != nil {
		return Model{}, fmt.Errorf("fingerprint testbench %q: %w", tb.Name, err)
	}

	modelsDir := filepath.Join(b.buildDir, "models")
	modelName := tb.Name + "-" + fingerprint[:16]
	modelDir := filepath.Join(modelsDir, modelName)
	binaryName := "V" + tb.TopModule

	model := Model{
		Testbench:        tb.Name,
		Fingerprint:      fingerprint,
		SimulatorVersion: b.simulatorVersion,
		Binary:           filepath.Join(modelDir, binaryName),
	}
	if fileExists(model.Binary) {
		model.Reused = true
		return model, nil
	}
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		return Model{}, fmt.Errorf("create models directory: %w", err)
	}

	started := time.Now()
	var compileErr error
	for attempt := 1; attempt <= buildAttempts; attempt++ {
		model.BuildAttempts = attempt

		tempDir, err := os.MkdirTemp(modelsDir, ".building-"+modelName+"-")
		if err != nil {
			return Model{}, fmt.Errorf("create temporary build directory: %w", err)
		}
		compileErr = b.runVerilator(ctx, tb, tempDir, binaryName)
		if compileErr != nil {
			// Keep the log of the failed attempt, then try again unless the
			// caller has given up.
			failedLog := filepath.Join(modelsDir, fmt.Sprintf("%s.build-failed-%d.log", modelName, attempt))
			if copyFile(filepath.Join(tempDir, "build.log"), failedLog) == nil {
				compileErr = fmt.Errorf("%w (full log: %s)", compileErr, failedLog)
			}
			os.RemoveAll(tempDir)
			if ctx.Err() != nil {
				break
			}
			continue
		}

		model.BuildSeconds = time.Since(started).Seconds()
		err = b.finishBuild(tb, &model, tempDir, modelDir)
		// After a successful rename the temporary directory is gone and this
		// does nothing.
		os.RemoveAll(tempDir)
		if err != nil {
			return Model{}, err
		}
		return model, nil
	}
	return Model{}, fmt.Errorf("build testbench %q failed after %d attempts: %w",
		tb.Name, model.BuildAttempts, compileErr)
}

// finishBuild verifies a freshly compiled model and moves it into place.
// Failures here are not retried: they are caused by the manifest or the file
// system, not by the compile step.
func (b *Builder) finishBuild(tb Testbench, model *Model, tempDir string, modelDir string) error {
	if err := checkDeclaredInputs(b.root, b.buildDir, tempDir, tb.InputFiles()); err != nil {
		return fmt.Errorf("testbench %q: %w", tb.Name, err)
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

	command := exec.CommandContext(ctx, b.verilator, args...)
	command.Dir = modelDir
	command.Stdout = logFile
	command.Stderr = logFile
	if err := command.Run(); err != nil {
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
