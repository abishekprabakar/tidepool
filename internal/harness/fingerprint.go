package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
)

// InputHash is the content hash of one input file.
type InputHash struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// HashFile returns the SHA-256 of a file's contents as lowercase hex.
func HashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// HashInputFiles hashes each listed file. Paths are relative to root and the
// result keeps their order.
func HashInputFiles(root string, paths []string) ([]InputHash, error) {
	hashes := make([]InputHash, 0, len(paths))
	for _, path := range paths {
		sum, err := HashFile(filepath.Join(root, path))
		if err != nil {
			return nil, fmt.Errorf("hash input file: %w", err)
		}
		hashes = append(hashes, InputHash{Path: path, SHA256: sum})
	}
	return hashes, nil
}

// writeField adds one named value to a hash. The value is prefixed with its
// length, so two different sequences of fields can never produce the same
// bytes (for example the flags ["-O3", "-x"] and ["-O3 -x"]).
func writeField(hasher hash.Hash, name string, value string) {
	fmt.Fprintf(hasher, "%s %d:%s\n", name, len(value), value)
}

// ModelFingerprint returns a SHA-256 over everything that decides what a
// compiled model does: the simulator version, the top module, the compile
// flags, and the path and contents of every input file.
//
// Lists are hashed in manifest order. Reordering files or flags therefore
// changes the fingerprint even when it would not change the model. That
// costs an unnecessary rebuild now and then, and can never cause a stale
// model to be reused.
//
// Not covered: the C++ compiler and system headers. Inside the worker image
// those are fixed by the image, whose digest is part of the result cache key.
func ModelFingerprint(root string, tb Testbench, simulatorVersion string) (string, error) {
	hasher := sha256.New()
	writeField(hasher, "format", "tidepool-model-v1")
	writeField(hasher, "simulator_version", simulatorVersion)
	writeField(hasher, "top_module", tb.TopModule)

	for _, flag := range tb.VerilatorFlags {
		writeField(hasher, "verilator_flag", flag)
	}
	for _, flag := range tb.CXXFlags {
		writeField(hasher, "cxx_flag", flag)
	}
	for _, dir := range tb.IncludeDirs {
		writeField(hasher, "include_dir", dir)
	}

	if err := writeFileList(hasher, root, "rtl_file", tb.RTLFiles); err != nil {
		return "", err
	}
	if err := writeFileList(hasher, root, "tb_file", tb.TBFiles); err != nil {
		return "", err
	}
	if err := writeFileList(hasher, root, "included_file", tb.IncludedFiles); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func writeFileList(hasher hash.Hash, root string, fieldName string, paths []string) error {
	hashes, err := HashInputFiles(root, paths)
	if err != nil {
		return err
	}
	for _, input := range hashes {
		writeField(hasher, fieldName, input.Path)
		writeField(hasher, "content_sha256", input.SHA256)
	}
	return nil
}
