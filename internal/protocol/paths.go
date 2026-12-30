package protocol

import (
	"errors"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// ReadBelow opens each component without following links.
func ReadBelow(root, rel string, limit int64) ([]byte, error) {
	if !filepath.IsLocal(rel) || filepath.Clean(rel) != rel || rel == "." {
		return nil, errors.New("invalid relative file path")
	}
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	dir, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { unix.Close(dir) }()
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(dir, part, dirFlags, 0)
		if err != nil {
			return nil, err
		}
		unix.Close(dir)
		dir = next
	}
	return readRegularAt(dir, parts[len(parts)-1], limit)
}
