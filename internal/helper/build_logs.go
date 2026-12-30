package helper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"stackbridge/internal/check"
	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
)

const (
	buildLogLimit = 8 << 20
	buildTailSize = 64 << 10
)

var (
	buildANSI = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	secretKey = regexp.MustCompile(`(?i)secret|token|password|passwd|api[_-]?key|credential|private[_-]?key|auth`)
	logSecret = regexp.MustCompile(`(?i)((?:[a-z0-9_-]*(?:secret|token|password|passwd|api[_-]?key|credential)[a-z0-9_-]*["']?\s*[:=]\s*|bearer\s+|authorization:\s+basic\s+))(?:"[^"]*"|'[^']*'|[^\s,;]+)`)
	urlSecret = regexp.MustCompile(`(://)[^/\s@]+@`)
)

type buildRecord struct {
	ID, Commit string
	Started    time.Time
}

func (a App) RecentBuilds(project string) ([]buildRecord, error) {
	if !protocol.Project.MatchString(project) {
		return nil, errors.New("invalid project")
	}
	files, err := a.buildFiles(project)
	if err != nil {
		return nil, err
	}
	builds := make([]buildRecord, 0)
	for _, path := range files[:min(len(files), 50)] {
		file, record, _, err := openBuildLog(path)
		if err == nil {
			file.Close()
			builds = append(builds, record)
		}
	}
	return builds, nil
}

type buildCapture struct {
	file       *os.File
	redact     *strings.Replacer
	line, tail []byte
	tooLong    bool
	privateKey bool
	written    int
	err        error
}

func (a App) buildFiles(project string) ([]string, error) {
	dir := filepath.Join(a.Config.Helper.State, "build-logs", project)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		if name, ok := strings.CutSuffix(entry.Name(), ".log"); ok {
			_, id, _ := strings.Cut(name, "_")
			if protocol.ID.MatchString(id) {
				files = append(files, filepath.Join(dir, entry.Name()))
			}
		}
	}
	slices.Reverse(files) // ReadDir sorts by name; the timestamp is the prefix.
	return files, nil
}

func (a App) startBuildLog(p config.Project, request protocol.Request, commit string, model check.Model) (*buildCapture, error) {
	dir := filepath.Join(a.Config.Helper.State, "build-logs", p.Name)
	if err := config.PrivateDir(dir); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	file, err := os.OpenFile(filepath.Join(dir, now.Format("20060102T150405.000000000")+"_"+request.ID+".log"),
		os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	if err := json.NewEncoder(file).Encode(buildRecord{request.ID, commit, now}); err != nil {
		file.Close()
		return nil, err
	}
	var values []string
	for _, service := range check.Object(model["services"]) {
		fields := check.Object(service)
		for _, env := range []check.Model{check.Object(fields["environment"]), check.Object(check.Object(fields["build"])["args"])} {
			for key, value := range env {
				if text := check.Text(value); secretKey.MatchString(key) && text != "" {
					values = append(values, strings.Split(text, "\n")...)
				}
			}
		}
	}
	slices.SortFunc(values, func(left, right string) int { return len(right) - len(left) })
	var replacements []string
	for _, value := range values {
		if value != "" {
			replacements = append(replacements, value, "[redacted]")
		}
	}
	capture := &buildCapture{file: file, redact: strings.NewReplacer(replacements...)}
	if files, err := a.buildFiles(p.Name); err == nil && len(files) > 10 {
		for _, old := range files[10:] {
			_ = os.Remove(old)
		}
	}
	return capture, nil
}

func (b *buildCapture) Write(data []byte) (int, error) {
	n := len(data)
	for len(data) > 0 {
		idx := bytes.IndexByte(data, '\n')
		part := data
		if idx >= 0 {
			part = data[:idx]
		}
		if !b.tooLong && len(b.line)+len(part) <= 32<<10 {
			b.line = append(b.line, part...)
		} else {
			b.tooLong = true
		}
		if idx < 0 {
			break
		}
		b.flushLine()
		data = data[idx+1:]
	}
	return n, nil
}

func (b *buildCapture) flushLine() {
	text := "[overlong build log line omitted]"
	if !b.tooLong {
		text = b.redact.Replace(protocol.Clean(buildANSI.ReplaceAllString(string(b.line), "")))
		privateKeyBegin := strings.Contains(text, "-----BEGIN ") && strings.Contains(text, "PRIVATE KEY-----")
		if b.privateKey || privateKeyBegin {
			b.privateKey = !(strings.Contains(text, "-----END ") && strings.Contains(text, "PRIVATE KEY-----"))
			text = "[redacted private key]"
		}
		text = urlSecret.ReplaceAllString(logSecret.ReplaceAllString(text, "${1}[redacted]"), "${1}[redacted]@")
	}
	b.line, b.tooLong = b.line[:0], false
	text += "\n"
	b.tail = append(b.tail, text...)
	if len(b.tail) > buildTailSize {
		next := len(b.tail) - buildTailSize
		if i := bytes.IndexByte(b.tail[next:], '\n'); i >= 0 {
			next += i + 1
		}
		b.tail = append(b.tail[:0], b.tail[next:]...)
	}
	if b.err == nil && b.written < buildLogLimit {
		if b.written+len(text) <= buildLogLimit {
			var n int
			n, b.err = b.file.WriteString(text)
			b.written += n
		} else {
			b.written = buildLogLimit
		}
	}
}

func (b *buildCapture) finish(exit int) error {
	if len(b.line) > 0 || b.tooLong {
		b.flushLine()
	}
	if b.err == nil && b.written >= buildLogLimit {
		_, b.err = fmt.Fprintf(b.file, "\n[log limit reached; final output follows]\n%s", b.tail)
	}
	if b.err == nil {
		_, b.err = fmt.Fprintf(b.file, "\n[Compose exit %d]\n", exit)
	}
	return errors.Join(b.err, b.file.Close())
}

func openBuildLog(path string) (*os.File, buildRecord, int64, error) {
	if err := config.Secure(path, false); err != nil {
		return nil, buildRecord{}, 0, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, buildRecord{}, 0, err
	}
	header, err := bufio.NewReader(file).ReadSlice('\n')
	var record buildRecord
	if err != nil || json.Unmarshal(header, &record) != nil {
		file.Close()
		return nil, record, 0, errors.New("build log has no complete header")
	}
	return file, record, int64(len(header)), nil
}

func tailText(text string, lines int) string {
	text = strings.TrimSuffix(text, "\n")
	for i := len(text) - 1; i >= 0; i-- {
		if text[i] == '\n' {
			lines--
			if lines == 0 {
				return text[i+1:] + "\n"
			}
		}
	}
	if text == "" {
		return ""
	}
	return text + "\n"
}

// BuildLogs reads private, already-redacted output without running an engine command.
func (a App) BuildLogs(ctx context.Context, project, id string, lines int, follow, list bool, out io.Writer) error {
	if !protocol.Project.MatchString(project) || id != "" && !protocol.ID.MatchString(id) {
		return errors.New("invalid project or request ID")
	}
	for {
		files, err := a.buildFiles(project)
		if err != nil {
			return err
		}
		for _, path := range files {
			if id != "" && !strings.HasSuffix(path, "_"+id+".log") {
				continue
			}
			file, record, start, err := openBuildLog(path)
			if err != nil {
				if follow {
					break // A new log may still be writing its header.
				}
				return err
			}
			if list {
				file.Close()
				fmt.Fprintf(out, "%s  %s  %s\n", record.Started.Local().Format(time.DateTime), record.ID, record.Commit)
				continue
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil {
				return err
			}
			end := info.Size()
			readFrom := start
			if lines > 0 {
				readFrom = max(start, end-buildTailSize)
			}
			data, err := io.ReadAll(io.NewSectionReader(file, readFrom, end-readFrom))
			if err != nil {
				return err
			}
			text := string(data)
			if readFrom > start {
				_, text, _ = strings.Cut(text, "\n")
			}
			if lines > 0 {
				text = tailText(text, lines)
			}
			if _, err := io.WriteString(out, text); err != nil || !follow {
				return err
			}
			if _, err := file.Seek(end, io.SeekStart); err != nil {
				return err
			}
			for {
				if _, err := io.Copy(out, file); err != nil {
					return err
				}
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(300 * time.Millisecond):
				}
			}
		}
		if list {
			return nil
		}
		if !follow {
			return os.ErrNotExist
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(300 * time.Millisecond):
		}
	}
}
