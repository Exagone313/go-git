//go:build unix

package dotgit

import (
	"os"
	"syscall"
)

// sameFile reports whether both describe the same file, and not one that
// replaced the other. os.SameFile does not accept the types of go-billy.
// Filesystems that are not on a disk have no such identity.
func sameFile(a, b os.FileInfo) bool {
	first, ok := a.Sys().(*syscall.Stat_t)
	second, ok2 := b.Sys().(*syscall.Stat_t)
	return !ok || !ok2 || first.Dev == second.Dev && first.Ino == second.Ino
}
