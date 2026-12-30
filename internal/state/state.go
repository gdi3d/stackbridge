// Package state manages trusted persistent files, atomic updates and audit.
package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
)

func Atomic(path string, data []byte) error {
	return atomicWrite(path, data, os.Rename)
}

// AtomicCreate publishes a complete file without replacing an existing entry.
func AtomicCreate(path string, data []byte) error {
	return atomicWrite(path, data, renameNoReplace)
}

var ErrFileChanged = errors.New("file changed while it was being updated")

// AtomicUpdate checks for intervening edits immediately before publishing.
func AtomicUpdate(path string, before, after []byte) error {
	return atomicWrite(path, after, func(from, to string) error {
		current, err := os.ReadFile(to)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, before) {
			return ErrFileChanged
		}
		return os.Rename(from, to)
	})
}

func atomicWrite(path string, data []byte, rename func(string, string) error) error {
	if err := config.PrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0600, rename)
}

// EditFile atomically updates an explicitly selected file without a private-directory
// requirement. It preserves permissions and checks the original file and content.
func EditFile(path string, info fs.FileInfo, before, after []byte) error {
	return atomicWriteFile(path, after, info.Mode().Perm(), func(from, to string) error {
		current, err := os.Lstat(to)
		if err != nil {
			return err
		}
		if !current.Mode().IsRegular() || !os.SameFile(info, current) || current.Mode() != info.Mode() {
			return ErrFileChanged
		}
		data, err := protocol.ReadBelow(filepath.Dir(to), filepath.Base(to), int64(len(before)))
		if err != nil || !bytes.Equal(data, before) {
			return ErrFileChanged
		}
		return os.Rename(from, to)
	})
}

func atomicWriteFile(path string, data []byte, mode fs.FileMode, rename func(string, string) error) error {
	directory := filepath.Dir(path)
	file, err := os.CreateTemp(directory, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return err
	}
	if mode != 0600 {
		if err := file.Chmod(mode); err != nil {
			return err
		}
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := rename(file.Name(), path); err != nil {
		return err
	}
	parent, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func JSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return Atomic(path, data)
}

func Load(path string, target any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func Lock(path string, nonblock bool) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	flags := unix.LOCK_EX
	if nonblock {
		flags |= unix.LOCK_NB
	}
	if err := unix.Flock(int(file.Fd()), flags); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

type Audit string

func (a Audit) Log(event, project string, fields map[string]any) error {
	dir := string(a)
	lock, err := Lock(filepath.Join(dir, "audit.lock"), false)
	if err != nil {
		return err
	}
	defer lock.Close()
	path := filepath.Join(dir, "audit.log")
	if info, err := os.Stat(path); err == nil && info.Size() >= 10<<20 {
		for i := 5; i > 0; i-- {
			source := path
			if i > 1 {
				source += "." + strconv.Itoa(i-1)
			}
			if err := os.Rename(source, path+"."+strconv.Itoa(i)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	if fields == nil {
		fields = map[string]any{}
	}
	fields["time"], fields["event"], fields["project"] = time.Now().UTC(), event, project
	if err := json.NewEncoder(file).Encode(fields); err != nil {
		return err
	}
	return file.Sync()
}
