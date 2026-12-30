package gitref

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
)

var Hash = regexp.MustCompile(`^(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)

type Reader struct{ Project, Common string }

type Head struct {
	Commit string `json:"commit"`
	Branch string `json:"branch,omitempty"`
}

func (r Reader) file(path string, limit int64) ([]byte, error) {
	for _, root := range []string{r.Project, r.Common} {
		if root != "" && config.Within(root, path) {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return nil, err
			}
			return protocol.ReadBelow(root, rel, limit)
		}
	}
	return nil, errors.New("git metadata is outside the configured roots")
}

func pointer(base, value string) (string, error) {
	value = strings.TrimSuffix(strings.TrimSuffix(value, "\n"), "\r")
	if value == "" || protocol.Clean(value) != value {
		return "", errors.New("invalid Git metadata pointer")
	}
	if filepath.IsAbs(value) {
		return filepath.Clean(value), nil
	}
	return filepath.Join(base, value), nil
}

func validRef(ref string) bool {
	if !strings.HasPrefix(ref, "refs/heads/") || !filepath.IsLocal(ref) ||
		strings.Contains(ref, "..") || strings.Contains(ref, "@{") ||
		strings.ContainsAny(ref, " ~^:?*[\\") || protocol.Clean(ref) != ref {
		return false
	}
	for part := range strings.SplitSeq(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") || strings.HasSuffix(part, ".") {
			return false
		}
	}
	return true
}

func (r Reader) Head() (Head, error) {
	var head Head
	gitdir := filepath.Join(r.Project, ".git")
	info, err := os.Lstat(gitdir)
	if err != nil {
		return head, err
	}
	if !info.IsDir() {
		data, err := r.file(gitdir, 4096)
		if err != nil {
			return head, err
		}
		value, ok := strings.CutPrefix(string(data), "gitdir: ")
		if !ok {
			return head, errors.New("invalid gitdir pointer")
		}
		gitdir, err = pointer(r.Project, value)
		if err != nil {
			return head, err
		}
	}
	data, err := r.file(filepath.Join(gitdir, "HEAD"), 4096)
	if err != nil {
		return head, err
	}
	value := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if Hash.MatchString(value) {
		head.Commit = value
		return head, nil
	}
	ref, ok := strings.CutPrefix(value, "ref: ")
	if !ok || !validRef(ref) {
		return head, errors.New("invalid Git HEAD")
	}
	head.Branch = strings.TrimPrefix(ref, "refs/heads/")
	common := gitdir
	data, err = r.file(filepath.Join(gitdir, "commondir"), 4096)
	if err == nil {
		common, err = pointer(gitdir, string(data))
		if err != nil {
			return head, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return head, err
	}
	data, err = r.file(filepath.Join(common, ref), 256)
	if err == nil {
		head.Commit = strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
		if Hash.MatchString(head.Commit) {
			return head, nil
		}
		return head, errors.New("invalid loose Git ref")
	}
	if !errors.Is(err, os.ErrNotExist) {
		return head, err
	}
	data, err = r.file(filepath.Join(common, "packed-refs"), 4<<20)
	if err != nil {
		return head, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		hash, name, ok := strings.Cut(line, " ")
		if ok && name == ref && Hash.MatchString(hash) {
			head.Commit = hash
			return head, nil
		}
	}
	return head, fmt.Errorf("git ref %q was not found", ref)
}
