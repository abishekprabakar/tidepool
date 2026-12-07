// Package logstore keeps job logs as files named by the SHA-256 of their
// content. The database stores only the hash.
//
// Naming a file by its content means a log is written once and never
// changed, two identical logs share one file, and a hash from the database
// can be checked against the file it points to.
package logstore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrNotFound means the store has no log with the given hash.
var ErrNotFound = errors.New("log not found")

// hashLength is the length of a SHA-256 in hex.
const hashLength = sha256.Size * 2

// Store is a directory of logs.
type Store struct {
	dir string
}

// Open returns a Store on dir, creating the directory if needed.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	return &Store{dir: dir}, nil
}

// Hash returns the name a log would be stored under.
func Hash(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// path returns where the log with the given hash lives. Logs are spread over
// 256 sub-directories by the first two hex digits, so no directory grows to
// hundreds of thousands of entries.
func (s *Store) path(hash string) string {
	return filepath.Join(s.dir, hash[:2], hash+".log")
}

// validHash reports whether hash looks like a SHA-256 in lower-case hex. A
// hash arrives in URLs and from the database; checking it keeps anything else
// from being used as a file name.
func validHash(hash string) bool {
	if len(hash) != hashLength {
		return false
	}
	for _, character := range hash {
		isDigit := character >= '0' && character <= '9'
		isHexLetter := character >= 'a' && character <= 'f'
		if !isDigit && !isHexLetter {
			return false
		}
	}
	return true
}

// Put stores a log and returns its hash. Storing the same content again does
// nothing.
func (s *Store) Put(content []byte) (string, error) {
	hash := Hash(content)
	finalPath := s.path(hash)
	if _, err := os.Stat(finalPath); err == nil {
		return hash, nil
	}

	if err := os.MkdirAll(filepath.Dir(finalPath), 0o755); err != nil {
		return "", fmt.Errorf("create log sub-directory: %w", err)
	}
	// Write to a temporary file and rename it, so a reader never sees half a
	// log and a crash leaves no file under the final name.
	temp, err := os.CreateTemp(filepath.Dir(finalPath), ".incoming-*")
	if err != nil {
		return "", fmt.Errorf("create temporary log file: %w", err)
	}
	tempPath := temp.Name()
	_, writeErr := temp.Write(content)
	closeErr := temp.Close()
	if writeErr != nil || closeErr != nil {
		os.Remove(tempPath)
		return "", fmt.Errorf("write log: %w", errors.Join(writeErr, closeErr))
	}
	if err := os.Chmod(tempPath, 0o644); err != nil {
		os.Remove(tempPath)
		return "", fmt.Errorf("set log permissions: %w", err)
	}
	if err := os.Rename(tempPath, finalPath); err != nil {
		os.Remove(tempPath)
		return "", fmt.Errorf("move log into place: %w", err)
	}
	return hash, nil
}

// Get returns the log with the given hash, or ErrNotFound.
func (s *Store) Get(hash string) ([]byte, error) {
	if !validHash(hash) {
		return nil, fmt.Errorf("%q is not a log hash: %w", hash, ErrNotFound)
	}
	content, err := os.ReadFile(s.path(hash))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("log %s: %w", hash, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("read log: %w", err)
	}
	return content, nil
}
