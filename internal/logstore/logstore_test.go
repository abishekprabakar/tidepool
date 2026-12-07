package logstore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "logs"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return store
}

func TestPutThenGetReturnsTheSameBytes(t *testing.T) {
	store := openTestStore(t)
	content := []byte("[soc_tb] PASS\nTB_RESULT status=pass cycles=100\n")

	hash, err := store.Put(content)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	// SHA-256 of the content, as "shasum -a 256" would print it.
	if hash != Hash(content) || len(hash) != 64 {
		t.Errorf("Put returned %q, want the SHA-256 of the content", hash)
	}
	got, err := store.Get(hash)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("Get returned %q, want %q", got, content)
	}
}

func TestKnownHashValue(t *testing.T) {
	// SHA-256 of the three bytes "abc", from FIPS 180-4.
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := Hash([]byte("abc")); got != want {
		t.Errorf("Hash(abc) = %s, want %s", got, want)
	}
}

func TestSameContentIsStoredOnce(t *testing.T) {
	store := openTestStore(t)
	content := []byte("identical log\n")

	first, err := store.Put(content)
	if err != nil {
		t.Fatalf("first Put: %v", err)
	}
	second, err := store.Put(content)
	if err != nil {
		t.Fatalf("second Put: %v", err)
	}
	if first != second {
		t.Errorf("the same content got two hashes: %s and %s", first, second)
	}

	files := 0
	err = filepath.WalkDir(store.dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			files++
			if strings.HasPrefix(entry.Name(), ".incoming-") {
				t.Errorf("temporary file left behind: %s", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk log directory: %v", err)
	}
	if files != 1 {
		t.Errorf("%d files in the store, want 1", files)
	}
}

func TestDifferentContentGetsDifferentHashes(t *testing.T) {
	store := openTestStore(t)
	first, err := store.Put([]byte("log one\n"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Put([]byte("log two\n"))
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Error("two different logs got the same hash")
	}
}

func TestEmptyLogCanBeStored(t *testing.T) {
	store := openTestStore(t)
	hash, err := store.Put(nil)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := store.Get(hash)
	if err != nil || len(got) != 0 {
		t.Errorf("Get of the empty log: %q, %v", got, err)
	}
}

func TestGetOfMissingLogIsNotFound(t *testing.T) {
	store := openTestStore(t)
	_, err := store.Get(Hash([]byte("never stored")))
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
}

// A hash comes from a URL. Nothing but 64 hex digits may reach the file
// system.
func TestGetRejectsAnythingThatIsNotAHash(t *testing.T) {
	store := openTestStore(t)
	// A file outside the store that a path traversal would reach.
	secret := filepath.Join(filepath.Dir(store.dir), "secret.log")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	notHashes := []string{
		"",
		"abc",
		"../secret",
		"../../../../etc/passwd",
		strings.Repeat("g", 64),                 // right length, not hex
		strings.Repeat("A", 64),                 // upper case is not what Hash produces
		strings.Repeat("a", 63) + "/",           // path separator
		"..%2fsecret" + strings.Repeat("a", 53), // encoded traversal
		strings.Repeat("a", 64) + "/../../secret", // too long
	}
	for _, candidate := range notHashes {
		content, err := store.Get(candidate)
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("Get(%q): got %q, %v; want ErrNotFound", candidate, content, err)
		}
	}
}
