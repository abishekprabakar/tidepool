package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// lockPollInterval is how often a waiting process retries the lock. Waiting
// is rare (it only happens while another process compiles the same model) and
// a compile takes seconds, so a coarse interval is fine.
const lockPollInterval = 100 * time.Millisecond

// lockFile takes an exclusive advisory lock on the file at path, creating the
// file if needed, and returns a function that releases it.
//
// The lock belongs to the open file, so it excludes other processes and other
// goroutines of this process alike. The kernel drops it if the holder dies,
// so a killed worker cannot leave a model locked forever.
//
// The lock is polled without blocking so that a cancelled context ends the
// wait.
func lockFile(ctx context.Context, path string) (unlock func(), err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}

	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			file.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-time.After(lockPollInterval):
		}
	}

	unlock = func() {
		// Closing the file releases the lock; unlocking first makes the
		// intent explicit.
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		file.Close()
	}
	return unlock, nil
}
