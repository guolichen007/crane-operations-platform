package filelock

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestTryLockContentionUnlockAndSubprocessKillRecovery(t *testing.T) {
	if os.Getenv("RF04_FILELOCK_HELPER") == "1" {
		lockPath := os.Getenv("RF04_FILELOCK_PATH")
		readyPath := os.Getenv("RF04_FILELOCK_READY")
		l, err := TryLock(lockPath)
		if err != nil {
			t.Fatalf("helper TryLock failed: %v", err)
		}
		_ = os.WriteFile(readyPath, []byte("HELD"), 0o600)
		// Hold OS lock until parent hard-kills this subprocess (avoid bare `select {}` which triggers Go deadlock detector when no other goroutines exist).
		time.Sleep(time.Hour)
		_ = l.Unlock()
		return
	}

	lockPath := filepath.Join(t.TempDir(), "test.lock")

	// 1. Same-process exclusion
	l1, err := TryLock(lockPath)
	if err != nil {
		t.Fatalf("first TryLock failed: %v", err)
	}
	if _, err := TryLock(lockPath); !errors.Is(err, ErrLocked) {
		t.Fatalf("expected ErrLocked on second TryLock, got %v", err)
	}
	if err := l1.Unlock(); err != nil {
		t.Fatalf("Unlock failed: %v", err)
	}

	// 2. LockBlocking serializes concurrent goroutines cleanly
	var wg sync.WaitGroup
	var active int
	var mu sync.Mutex
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			lk, err := LockBlocking(ctx, lockPath)
			if err != nil {
				t.Errorf("LockBlocking failed: %v", err)
				return
			}
			mu.Lock()
			active++
			if active != 1 {
				t.Errorf("concurrent lock holders=%d", active)
			}
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			active--
			mu.Unlock()
			_ = lk.Unlock()
		}()
	}
	wg.Wait()

	// 3. Cross-process exclusion + kernel auto-release on hard SIGKILL/TerminateProcess (no stale PID file!)
	readyPath := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestTryLockContentionUnlockAndSubprocessKillRecovery$")
	cmd.Env = append(os.Environ(),
		"RF04_FILELOCK_HELPER=1",
		"RF04_FILELOCK_PATH="+lockPath,
		"RF04_FILELOCK_READY="+readyPath,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if _, err := os.Stat(readyPath); err != nil {
		_ = cmd.Process.Kill()
		t.Fatal("helper did not become ready")
	}

	// While child holds OS lock, parent MUST get ErrLocked!
	if _, err := TryLock(lockPath); !errors.Is(err, ErrLocked) {
		_ = cmd.Process.Kill()
		t.Fatalf("parent must get ErrLocked while subprocess holds OS lock, got %v", err)
	}

	// Hard-kill child without calling Unlock()!
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	_ = cmd.Wait()

	// Kernel automatically released OS lock -> parent MUST acquire immediately with zero unlink race!
	l2, err := TryLock(lockPath)
	if err != nil {
		t.Fatalf("TryLock after subprocess hard-kill failed: %v", err)
	}
	_ = l2.Unlock()
}
