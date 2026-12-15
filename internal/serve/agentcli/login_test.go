//go:build !windows

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package agentcli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// replaceFile swaps path for a new file by rename, as the login writer does.
func replaceFile(t *testing.T, path, body string) {
	t.Helper()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func newMirror(t *testing.T, body string) (*LoginMirror, string) {
	t.Helper()
	src := filepath.Join(t.TempDir(), ".credentials.json")
	if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := NewLoginMirror(src, filepath.Join(t.TempDir(), "claude-login"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return m, src
}

func TestLoginMirrorCopiesWithPrivateModes(t *testing.T) {
	m, _ := newMirror(t, `{"a":"first"}`)
	if got := readFile(t, m.Path()); got != `{"a":"first"}` {
		t.Fatalf("copy %q", got)
	}
	di, err := os.Stat(m.Dir())
	if err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("dir %v, %v", di, err)
	}
	fi, err := os.Stat(m.Path())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file %v, %v", fi, err)
	}
	entries, _ := os.ReadDir(m.Dir())
	if len(entries) != 1 {
		t.Fatalf("temp files left: %v", entries)
	}
}

func TestLoginMirrorFollowsASourceReplacedByRename(t *testing.T) {
	m, src := newMirror(t, `{"a":"first"}`)
	replaceFile(t, src, `{"a":"second"}`)
	if err := m.Refresh(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, m.Path()); got != `{"a":"second"}` {
		t.Fatalf("copy %q after the source was replaced", got)
	}
}

func TestLoginMirrorKeepsTheCopyWhenTheSourceIsUnusable(t *testing.T) {
	m, src := newMirror(t, `{"a":"first"}`)
	replaceFile(t, src, `{"a":`)
	if err := m.Refresh(); err == nil {
		t.Fatal("a half-written source was accepted")
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(); err == nil {
		t.Fatal("a missing source was accepted")
	}
	if got := readFile(t, m.Path()); got != `{"a":"first"}` {
		t.Fatalf("copy %q", got)
	}
}

func TestLoginMirrorMakesNoCopyWithoutASource(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "claude-login")
	if _, err := NewLoginMirror(filepath.Join(t.TempDir(), "none.json"), dir, nil); err == nil {
		t.Fatal("a missing source was accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, ".credentials.json")); !os.IsNotExist(err) {
		t.Fatalf("a copy exists: %v", err)
	}
}

func TestLoginMirrorRestoresADeletedCopy(t *testing.T) {
	m, _ := newMirror(t, `{"a":"first"}`)
	if err := os.Remove(m.Path()); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, m.Path()); got != `{"a":"first"}` {
		t.Fatalf("copy %q", got)
	}
}

func TestLoginMirrorWatchRefreshes(t *testing.T) {
	m, src := newMirror(t, `{"a":"first"}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Watch(ctx, 10*time.Millisecond)
	replaceFile(t, src, `{"a":"second"}`)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(readFile(t, m.Path()), "second") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the watcher did not copy the renewed login")
}

func TestClaudeExecRefreshesTheLoginCopyBeforeTheRun(t *testing.T) {
	f := newFixture(t)
	m, src := newMirror(t, `{"a":"first"}`)
	replaceFile(t, src, `{"a":"second"}`)
	bin := writeScript(t, t.TempDir(), "claude", recorder(f.rec)+
		`cp "$CLAUDE_CONFIG_DIR/.credentials.json" `+f.rec+"/login\n"+claudeResultScript(t))
	c := Claude{Bin: bin, SettingsFile: writeSettings(t, "{}"), CredentialsFile: src, Login: m}
	if _, err := c.Exec(context.Background(), f.inv("review")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(f.rec, "login")); got != `{"a":"second"}` {
		t.Fatalf("the run saw %q", got)
	}
	if target, _ := os.Readlink(filepath.Join(f.run.Home, ".credentials.json")); target != m.Path() {
		t.Fatalf("link %q, want the copy %q", target, m.Path())
	}
}

func TestClaudeExecFailsWhenTheLoginCannotBeRefreshed(t *testing.T) {
	f := newFixture(t)
	m, src := newMirror(t, `{"a":"first"}`)
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	_, err := Claude{Bin: "/bin/true", SettingsFile: writeSettings(t, "{}"), Login: m}.Exec(context.Background(), f.inv("review"))
	if err == nil || !strings.Contains(err.Error(), "claude login") {
		t.Fatalf("err %v", err)
	}
}
