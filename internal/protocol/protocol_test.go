package protocol

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSharedFilesystem(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("immutable"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := Open(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, folder := range []string{"requests", "results"} {
		path := filepath.Join(base, folder)
		if err := os.Symlink(filepath.Dir(outside), path); err != nil {
			t.Fatal(err)
		}
		if dir, err := root.Child(folder, true); err == nil {
			dir.Close()
			t.Fatal("followed directory symlink:", folder)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	results, err := root.Child("results", true)
	if err != nil {
		t.Fatal(err)
	}
	defer results.Close()
	dir := filepath.Join(base, "results")
	for name, create := range map[string]func(string) error{
		"passwd":  func(path string) error { return os.Symlink("/etc/passwd", path) },
		"outside": func(path string) error { return os.Symlink(outside, path) },
		"fifo":    func(path string) error { return unix.Mkfifo(path, 0600) },
		"hard":    func(path string) error { return os.Link(outside, path) },
		"huge":    func(path string) error { return os.WriteFile(path, []byte(strings.Repeat("x", 4096)), 0600) },
	} {
		if err := create(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		if _, err := results.Read(name, 1000); err == nil {
			t.Fatalf("unsafe read: %s", name)
		}
	}
	if err := results.Write("outside", map[string]string{"status": "ok"}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "immutable" {
		t.Fatalf("outside file changed: %q, %v", data, err)
	}
}

func TestStrictRequests(t *testing.T) {
	for _, input := range []string{
		`{`, `{"id":"good1234","project":"app","action":"up","args":{},"unknown":true}`,
		`{"id":"good1234","project":"app","action":"up","args":{"commit":"x","commit":"y"}}`,
		`{"ID":"good1234","project":"app","action":"up","args":{}}`,
		`{"id":"../good1234","project":"app","action":"up","args":{}}`,
		`{"id":"short","project":"app","action":"up","args":{}}`,
		`{"id":"good1234","project":"app","action":"up","args":null}`,
	} {
		if _, err := Parse([]byte(input), "good1234"); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
	if _, err := Parse([]byte(`{"id":"good1234","project":"app","action":"up","args":{}}`), "good1234"); err != nil {
		t.Error(err)
	}
}
