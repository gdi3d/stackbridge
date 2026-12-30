package gitref

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestHead(t *testing.T) {
	hash := strings.Repeat("a", 40)
	t.Run("detached and branch without git", func(t *testing.T) {
		root, bin := t.TempDir(), t.TempDir()
		executed := filepath.Join(bin, "executed")
		write(t, filepath.Join(bin, "git"), "#!/bin/sh\n: > '"+executed+"'\nexit 1\n")
		if err := os.Chmod(filepath.Join(bin, "git"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		write(t, filepath.Join(root, ".git", "config"), "[core]\nfsmonitor = git\n")
		write(t, filepath.Join(root, ".git", "HEAD"), hash+"\n")
		r := Reader{Project: root}
		if head, err := r.Head(); err != nil || head.Commit != hash || head.Branch != "" {
			t.Fatalf("%+v %v", head, err)
		}
		write(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
		write(t, filepath.Join(root, ".git", "refs", "heads", "main"), hash+"\n")
		if head, err := r.Head(); err != nil || head.Commit != hash || head.Branch != "main" {
			t.Fatalf("%+v %v", head, err)
		}
		if _, err := os.Stat(executed); !os.IsNotExist(err) {
			t.Fatal("git should never execute")
		}
	})
	t.Run("external common directory and packed refs", func(t *testing.T) {
		root, common := t.TempDir(), filepath.Join(t.TempDir(), ".git")
		gitdir := filepath.Join(common, "worktrees", "one")
		write(t, filepath.Join(root, ".git"), "gitdir: "+gitdir+"\n")
		write(t, filepath.Join(gitdir, "HEAD"), "ref: refs/heads/feature/one\n")
		write(t, filepath.Join(gitdir, "commondir"), "../..\n")
		write(t, filepath.Join(common, "packed-refs"), "# pack-refs\n"+hash+" refs/heads/feature/one\n")
		if head, err := (Reader{Project: root, Common: common}).Head(); err != nil || head.Commit != hash || head.Branch != "feature/one" {
			t.Fatalf("%+v %v", head, err)
		}
		if _, err := (Reader{Project: root}).Head(); err == nil {
			t.Fatal("external gitdir without configuration accepted")
		}
		write(t, filepath.Join(gitdir, "commondir"), "../../..\n")
		if _, err := (Reader{Project: root, Common: common}).Head(); err == nil {
			t.Fatal("escaped commondir accepted")
		}
	})
	t.Run("invalid pointers and oversized HEAD", func(t *testing.T) {
		root := t.TempDir()
		write(t, filepath.Join(root, ".git"), "gitdir: ../../../outside\n")
		r := Reader{Project: root}
		if _, err := r.Head(); err == nil {
			t.Fatal("escaped gitdir accepted")
		}
		if err := os.Remove(filepath.Join(root, ".git")); err != nil {
			t.Fatal(err)
		}
		for _, invalid := range []string{strings.Repeat("x", 4097), "ref: refs/heads/../../outside"} {
			write(t, filepath.Join(root, ".git", "HEAD"), invalid)
			if _, err := r.Head(); err == nil {
				t.Fatal("invalid HEAD accepted")
			}
		}
	})
}
