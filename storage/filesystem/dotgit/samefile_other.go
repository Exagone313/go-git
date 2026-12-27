//go:build !unix

package dotgit

import "os"

// sameFile is only needed where an open file can be replaced.
func sameFile(os.FileInfo, os.FileInfo) bool { return true }
