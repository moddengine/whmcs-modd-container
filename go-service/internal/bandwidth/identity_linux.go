package bandwidth

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// An inode number can be reused after a rotation is evicted from the backlog.
func fileGeneration(file *os.File) string {
	fd := int(file.Fd())
	var info unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BTIME, &info); err == nil && info.Mask&unix.STATX_BTIME != 0 {
		return fmt.Sprintf(":%d.%09d", info.Btime.Sec, info.Btime.Nsec)
	}
	if handle, _, err := unix.NameToHandleAt(fd, "", unix.AT_EMPTY_PATH); err == nil {
		return fmt.Sprintf(":handle-%d-%x", handle.Type(), handle.Bytes())
	}
	return ""
}
