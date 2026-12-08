//go:build !unix

package crawler

import "os"

// lockFile does nothing here. Outside Unix, running two crawls on one
// state directory is not detected.
func lockFile(*os.File) error { return nil }
