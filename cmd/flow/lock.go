package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// lockWait gives an earlier process time to stop: up to a second to see that
// COGNIX[WS] is gone, and stopWait for its commands.
const lockWait = 8 * time.Second

// lockData makes this process the only one that serves a data folder, until it
// ends. Two would each take the other's checks for what an earlier start left.
func lockData(ctx context.Context, data string, wait time.Duration) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(data, "serve.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for until := time.Now().Add(wait); ; time.Sleep(50 * time.Millisecond) {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) || ctx.Err() != nil || time.Now().After(until) {
			break
		}
	}
	if err == nil {
		// Only to name this process to another one.
		_ = f.Truncate(0)
		_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0)
		return f, nil
	}
	defer f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		pid, _ := io.ReadAll(io.LimitReader(f, 20))
		return nil, fmt.Errorf("Another Dev flow process (%s) still serves %s, so this one changed nothing and ends. Stop that process, then start this one again.", pid, data)
	}
	return nil, fmt.Errorf("Dev flow could not lock its data folder %s: %w", data, err)
}
