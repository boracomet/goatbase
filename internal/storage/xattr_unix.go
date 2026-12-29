//go:build linux || darwin

package storage

import (
	"os"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// The attribute names are those of the original on each platform.
var attrPrefix = map[string]string{"darwin": "com.apple.metadata.supabase.", "linux": "user.supabase."}[runtime.GOOS]

func setAttr(file, name, value string) {
	if value != "" {
		_ = unix.Setxattr(file, attrPrefix+name, []byte(value), 0)
	}
}

func getAttr(file, name string) string {
	buf := make([]byte, 1024)
	n, err := unix.Getxattr(file, attrPrefix+name, buf)
	if err == unix.ERANGE {
		buf = make([]byte, 64<<10)
		n, err = unix.Getxattr(file, attrPrefix+name, buf)
	}
	if err != nil {
		return ""
	}
	return string(buf[:n])
}

func inode(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}
