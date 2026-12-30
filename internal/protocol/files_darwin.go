package protocol

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Use the polling fallback on macOS instead of watching an untrusted path
// by name. Darwin does not expose a procfs path for the pinned directory.
func (d *Dir) WatchPath() string { return "" }

func readRegularAt(dirfd int, name string, limit int64) ([]byte, error) {
	var before unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &before, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if err := validateRegular(before, limit); err != nil {
		return nil, err
	}
	// Darwin has no O_PATH. Do not follow links or block on a file switched
	// to a FIFO, and validate the opened inode before reading any bytes.
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil {
		return nil, err
	}
	if err := validateRegular(after, limit); err != nil {
		return nil, err
	}
	if before.Dev != after.Dev || before.Ino != after.Ino {
		return nil, errors.New("file changed while opening")
	}
	return readBounded(file, limit)
}
