package protocol

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// WatchPath pins inotify registration to an already opened directory.
func (d *Dir) WatchPath() string { return fmt.Sprintf("/proc/self/fd/%d", d.file.Fd()) }

func readRegularAt(dirfd int, name string, limit int64) ([]byte, error) {
	// O_PATH pins the inode without opening device files or FIFOs for I/O.
	fd, err := unix.Openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return nil, err
	}
	if err := validateRegular(stat, limit); err != nil {
		return nil, err
	}
	file, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readBounded(file, limit)
}
