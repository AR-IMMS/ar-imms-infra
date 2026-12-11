//go:build !windows

package journal

import (
	"fmt"
	"os"
	"syscall"
)

func acquireFileLock(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("another chaos-runner instance holds %s: %w", f.Name(), err)
	}
	return nil
}

func releaseFileLock(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
