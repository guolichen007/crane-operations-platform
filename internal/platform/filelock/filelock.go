// Package filelock provides cross-process and in-process exclusive file locking backed by
// OS kernel primitives (Linux/Unix flock, Windows LockFileEx).
//
// Design guarantees (R-F04 P0-05 / R08 / R07):
//   - No PID-file TOCTOU race: lock files are NEVER unlinked on Unlock or contention.
//   - Kernel automatically releases locks on process crash (SIGKILL / TerminateProcess / power loss).
//   - No EPERM / OpenProcess error is ever misclassified as "process dead".
//   - In-process registry guarantees same-process double-acquisition also fails cleanly.
package filelock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrLocked is returned by TryLock when another process or goroutine holds the lock.
var ErrLocked = errors.New("file lock is already held")

var (
	inProcMu    sync.Mutex
	inProcLocks = map[string]bool{}
)

// Lock represents an acquired OS-native exclusive lock on a path.
type Lock struct {
	mu      sync.Mutex
	absPath string
	file    *os.File
	closed  bool
}

func normalizePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

// TryLock acquires an exclusive OS-level lock without blocking.
// Returns ErrLocked if already held in-process or by another OS process.
func TryLock(path string) (*Lock, error) {
	abs, err := normalizePath(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, err
	}

	inProcMu.Lock()
	if inProcLocks[abs] {
		inProcMu.Unlock()
		return nil, fmt.Errorf("%w (%s)", ErrLocked, abs)
	}
	inProcLocks[abs] = true
	inProcMu.Unlock()

	releaseInProc := func() {
		inProcMu.Lock()
		delete(inProcLocks, abs)
		inProcMu.Unlock()
	}

	f, err := os.OpenFile(abs, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		releaseInProc()
		return nil, err
	}
	if err := osTryLock(f); err != nil {
		_ = f.Close()
		releaseInProc()
		if errors.Is(err, ErrLocked) {
			return nil, fmt.Errorf("%w (%s)", ErrLocked, abs)
		}
		return nil, err
	}
	return &Lock{absPath: abs, file: f}, nil
}

// LockBlocking acquires an exclusive OS-level lock, retrying until acquired or ctx is canceled.
// Used by short critical sections like concurrent CLI writes to external-revocations.json (R07).
func LockBlocking(ctx context.Context, path string) (*Lock, error) {
	for {
		l, err := TryLock(path)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, ErrLocked) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(15 * time.Millisecond):
		}
	}
}

// Unlock releases the OS lock and closes the handle. It intentionally NEVER deletes the lock file
// so concurrent waiters/openers never experience inode-unlinking TOCTOU races.
func (l *Lock) Unlock() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	uerr := osUnlock(l.file)
	cerr := l.file.Close()
	inProcMu.Lock()
	delete(inProcLocks, l.absPath)
	inProcMu.Unlock()
	if uerr != nil {
		return uerr
	}
	return cerr
}
