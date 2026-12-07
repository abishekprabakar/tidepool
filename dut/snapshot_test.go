// Package dut holds the design under test. Its only Go code is this test,
// which checks that the snapshot has not been edited by accident.
package dut

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const snapshotDir = "rv-secure-boot-soc"

// Every file in the snapshot must match the checksum recorded when it was
// copied from the source project, and there must be no extra files. The
// benchmark edits an RTL file on purpose to test cache invalidation; this
// test is what notices if such an edit is left behind.
func TestSnapshotMatchesChecksums(t *testing.T) {
	sumsFile, err := os.Open("SHA256SUMS")
	if err != nil {
		t.Fatalf("open checksum list: %v", err)
	}
	defer sumsFile.Close()

	recorded := make(map[string]string)
	scanner := bufio.NewScanner(sumsFile)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 {
			t.Fatalf("malformed checksum line: %q", scanner.Text())
		}
		recorded[fields[1]] = fields[0]
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read checksum list: %v", err)
	}
	if len(recorded) == 0 {
		t.Fatal("checksum list is empty")
	}

	for path, want := range recorded {
		data, err := os.ReadFile(filepath.Join(snapshotDir, path))
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:])
		if got != want {
			t.Errorf("%s has been modified: checksum %s, recorded %s", path, got, want)
		}
	}

	// Files under rtl/ and generated/ that the list does not know about.
	for _, subdir := range []string{"rtl", "generated"} {
		walkRoot := filepath.Join(snapshotDir, subdir)
		err := filepath.WalkDir(walkRoot, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			relative, err := filepath.Rel(snapshotDir, path)
			if err != nil {
				return err
			}
			if _, known := recorded[filepath.ToSlash(relative)]; !known {
				t.Errorf("%s is in the snapshot but not in the checksum list", relative)
			}
			return nil
		})
		if err != nil {
			t.Errorf("walk %s: %v", walkRoot, err)
		}
	}
}
