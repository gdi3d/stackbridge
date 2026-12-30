// Package protocol handles the untrusted filesystem transport and its wire types.
package protocol

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	BuildLogQueue    = "build-log-requests"
	ExchangeInboxEnv = "STACKBRIDGE_EXCHANGE_INBOX"
)

var (
	ID      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{7,63}$`)
	Project = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	Name    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
)

type Request struct {
	ID      string          `json:"id"`
	Project string          `json:"project"`
	Action  string          `json:"action"`
	Args    json.RawMessage `json:"args"`
	Reason  string          `json:"reason,omitempty"`
}

type Refusal struct {
	Rule    string `json:"rule"`
	Service string `json:"service,omitempty"`
	Detail  string `json:"detail"`
}

type Result struct {
	ID       string     `json:"id"`
	Status   string     `json:"status"`
	Project  string     `json:"project"`
	Action   string     `json:"action"`
	Started  time.Time  `json:"started_at"`
	Finished *time.Time `json:"finished_at,omitempty"`
	ExitCode int        `json:"exit_code"`
	Output   string     `json:"output,omitempty"`
	Data     any        `json:"data,omitempty"`
	Refusals []Refusal  `json:"refusals,omitempty"`
	Proposal any        `json:"proposal,omitempty"`

	// ActivitySummary is local display metadata; it is not part of the result protocol.
	ActivitySummary string `json:"-"`
}

func RandomID() string {
	var value [16]byte
	_, _ = rand.Read(value[:])
	return hex.EncodeToString(value[:])
}

func Clean(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, value)
}

func Strict(data []byte, target any) error {
	// encoding/json accepts case-folded and duplicate field names. Check the
	// token stream first so an ambiguous object cannot enter the queue.
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := scanJSON(decoder, reflect.TypeOf(target), 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("expected exactly one JSON value")
	}
	decoder = json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

func jsonFields(value reflect.Type) map[string]reflect.Type {
	fields := map[string]reflect.Type{}
	for i := 0; i < value.NumField(); i++ {
		field := value.Field(i)
		if !field.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" && field.Anonymous && field.Type.Kind() == reflect.Struct {
			for key, child := range jsonFields(field.Type) {
				fields[key] = child
			}
			continue
		}
		if name == "" {
			name = field.Name
		}
		fields[name] = field.Type
	}
	return fields
}

func scanJSON(decoder *json.Decoder, value reflect.Type, depth int) error {
	if depth > 64 {
		return errors.New("JSON nesting exceeds 64 levels")
	}
	for value != nil && value.Kind() == reflect.Pointer {
		value = value.Elem()
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := map[string]bool{}
		var fields map[string]reflect.Type
		if value != nil && value.Kind() == reflect.Struct {
			fields = jsonFields(value)
		}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name := key.(string)
			if seen[name] {
				return fmt.Errorf("duplicate JSON field %q", name)
			}
			seen[name] = true
			var child reflect.Type
			if fields != nil {
				child = fields[name]
				if child == nil {
					return fmt.Errorf("unknown JSON field %q", name)
				}
			} else if value != nil && value.Kind() == reflect.Map {
				child = value.Elem()
			}
			if err := scanJSON(decoder, child, depth+1); err != nil {
				return err
			}
		}
	case json.Delim('['):
		var child reflect.Type
		if value != nil && (value.Kind() == reflect.Slice || value.Kind() == reflect.Array) {
			child = value.Elem()
		}
		for decoder.More() {
			if err := scanJSON(decoder, child, depth+1); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = decoder.Token()
	return err
}

func Parse(data []byte, id string) (Request, error) {
	var request Request
	if !utf8.Valid(data) {
		return request, errors.New("invalid UTF-8")
	}
	if err := Strict(data, &request); err != nil {
		return request, err
	}
	if !ID.MatchString(id) || request.ID != id || !Project.MatchString(request.Project) {
		return request, errors.New("invalid request ID or project")
	}
	if utf8.RuneCountInString(request.Reason) > 500 {
		return request, errors.New("reason exceeds 500 characters")
	}
	request.Reason = Clean(request.Reason)
	if len(request.Args) == 0 {
		request.Args = json.RawMessage("{}")
	}
	if bytes.TrimSpace(request.Args)[0] != '{' {
		return request, errors.New("args must be an object")
	}
	return request, nil
}

type Dir struct{ file *os.File }

func Open(path string) (*Dir, error) {
	fd, err := unix.Open(path, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return &Dir{os.NewFile(uintptr(fd), path)}, nil
}

func (d *Dir) Close() error { return d.file.Close() }

func (d *Dir) Child(name string, create bool) (*Dir, error) {
	created := false
	if create {
		err := unix.Mkdirat(int(d.file.Fd()), name, 0770)
		if err != nil && err != unix.EEXIST {
			return nil, err
		}
		created = err == nil
	}
	fd, err := unix.Openat(int(d.file.Fd()), name, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if created {
		// Serve runs with umask 077; the transport is intentionally shared.
		if err := unix.Fchmod(fd, 0770); err != nil {
			unix.Close(fd)
			return nil, err
		}
	}
	return &Dir{os.NewFile(uintptr(fd), name)}, nil
}

type Entry struct {
	Name     string
	Modified time.Time
	Regular  bool
}

func (d *Dir) Entries(hidden bool) ([]Entry, error) {
	scan, err := d.Child(".", false)
	if err != nil {
		return nil, err
	}
	defer scan.Close()
	var entries []Entry
	for {
		names, err := scan.file.Readdirnames(128)
		for _, name := range names {
			if !hidden && strings.HasPrefix(name, ".") {
				continue
			}
			var stat unix.Stat_t
			if unix.Fstatat(int(d.file.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW) == nil {
				entries = append(entries, Entry{name, time.Unix(stat.Mtim.Sec, stat.Mtim.Nsec), stat.Mode&unix.S_IFMT == unix.S_IFREG && stat.Nlink == 1})
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(entries, func(a, b Entry) int {
		if order := a.Modified.Compare(b.Modified); order != 0 {
			return order
		}
		return strings.Compare(a.Name, b.Name)
	})
	return entries, nil
}

func (d *Dir) Remove(name string) error {
	err := unix.Unlinkat(int(d.file.Fd()), name, 0)
	if err == unix.EISDIR || err == unix.EPERM {
		return unix.Unlinkat(int(d.file.Fd()), name, unix.AT_REMOVEDIR)
	}
	return err
}

func (d *Dir) Read(name string, limit int64) ([]byte, error) {
	return readRegularAt(int(d.file.Fd()), name, limit)
}

func validateRegular(stat unix.Stat_t, limit int64) error {
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 || stat.Size > limit {
		return errors.New("expected a single-link regular file within the size limit")
	}
	return nil
}

func readBounded(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("file exceeds size limit")
	}
	return data, err
}

func (d *Dir) Write(name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	tmp := ".tmp-" + RandomID()
	dirfd := int(d.file.Fd())
	fd, err := unix.Openat(dirfd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(dirfd, tmp, 0)
	file := os.NewFile(uintptr(fd), tmp)
	defer file.Close()
	if _, err = file.Write(data); err != nil {
		return err
	}
	if err = file.Chmod(0660); err != nil {
		return err
	}
	return unix.Renameat(dirfd, tmp, dirfd, name)
}
