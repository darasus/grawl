//go:build unix

package crawler

import (
	"os"
	"syscall"
)

// lockFile takes an exclusive lock on f without waiting. It fails if
// another process (or another open of the same file) holds the lock.
//
// The kernel drops the lock when the file is closed or the process dies,
// so a crash never leaves a stale lock behind, which a lock made by
// creating a "crawl.lock" file would.
//
// The //go:build line at the top compiles this file only on Unix systems.
// It is how Go does platform-specific code: no #ifdef, no runtime check,
// just one file per platform with the same function in each.
func lockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
