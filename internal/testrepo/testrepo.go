// Package testrepo gives tests a private, writable copy of the design and the
// testbenches, so a test can edit an RTL file and watch what that does to
// fingerprints, builds and the result cache without touching the checkout.
package testrepo

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// Copy copies the dut/ and tb/ trees from sourceRoot into a new temporary
// directory and returns that directory. It is removed when the test ends.
func Copy(t testing.TB, sourceRoot string) string {
	t.Helper()
	destinationRoot := t.TempDir()
	for _, tree := range []string{"dut", "tb"} {
		copyTree(t, filepath.Join(sourceRoot, tree), filepath.Join(destinationRoot, tree))
	}
	return destinationRoot
}

func copyTree(t testing.TB, source string, destination string) {
	t.Helper()
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, content, 0o644)
	})
	if err != nil {
		t.Fatalf("copy %s: %v", source, err)
	}
}

// AppendLine adds one line to a file below root, which is the simplest edit
// that changes a file's content hash without changing what it means when the
// line is a comment.
func AppendLine(t testing.TB, root string, relativePath string, line string) {
	t.Helper()
	path := filepath.Join(root, relativePath)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open %s: %v", relativePath, err)
	}
	if _, err := file.WriteString(line + "\n"); err != nil {
		file.Close()
		t.Fatalf("append to %s: %v", relativePath, err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close %s: %v", relativePath, err)
	}
}
