//go:build unix

package config

import (
	"os"
	"syscall"
)

// owner returns the uid that owns a file.
func owner(info os.FileInfo) (int, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}

	return int(st.Uid), true
}
