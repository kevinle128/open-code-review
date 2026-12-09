// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package agentcli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeRepoFile(t *testing.T, repo, rel, text string) {
	t.Helper()
	p := filepath.Join(repo, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRepoInstructionsRootOnly(t *testing.T) {
	repo := t.TempDir()
	writeRepoFile(t, repo, "AGENTS.md", "root rules")
	got := RepoInstructions(repo, []string{"src/a.go"}, 0)
	if !strings.Contains(got, "# Repository instructions") || !strings.Contains(got, "## `AGENTS.md`\n\nroot rules") {
		t.Fatalf("got %q", got)
	}
}

func TestRepoInstructionsNestedDirsRootFirstAndDeduped(t *testing.T) {
	repo := t.TempDir()
	writeRepoFile(t, repo, "AGENTS.md", "root rules")
	writeRepoFile(t, repo, "pkg/AGENTS.md", "pkg rules")
	writeRepoFile(t, repo, "pkg/sub/AGENTS.md", "sub rules")
	got := RepoInstructions(repo, []string{"pkg/sub/a.go", "pkg/sub/b.go", "pkg/c.go", "top.go"}, 0)
	for _, s := range []string{"root rules", "pkg rules", "sub rules"} {
		if strings.Count(got, s) != 1 {
			t.Fatalf("%q appears %d times in %q", s, strings.Count(got, s), got)
		}
	}
	r, p, s := strings.Index(got, "root rules"), strings.Index(got, "pkg rules"), strings.Index(got, "sub rules")
	if !(r < p && p < s) {
		t.Fatalf("order root=%d pkg=%d sub=%d", r, p, s)
	}
	if !strings.Contains(got, "## `pkg/sub/AGENTS.md`") {
		t.Fatalf("label missing: %q", got)
	}
}

func TestRepoInstructionsFallsBackToClaudeMD(t *testing.T) {
	repo := t.TempDir()
	writeRepoFile(t, repo, "CLAUDE.md", "claude rules")
	writeRepoFile(t, repo, "pkg/AGENTS.md", "agents rules")
	writeRepoFile(t, repo, "pkg/CLAUDE.md", "ignored claude rules")
	got := RepoInstructions(repo, []string{"pkg/a.go"}, 0)
	if !strings.Contains(got, "## `CLAUDE.md`\n\nclaude rules") || !strings.Contains(got, "agents rules") || strings.Contains(got, "ignored") {
		t.Fatalf("got %q", got)
	}
}

func TestRepoInstructionsEmptyWithoutFiles(t *testing.T) {
	if got := RepoInstructions(t.TempDir(), []string{"a.go"}, 0); got != "" {
		t.Fatalf("got %q", got)
	}
	if got := RepoInstructions(filepath.Join(t.TempDir(), "missing"), nil, 0); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestRepoInstructionsCutsAtTheCap(t *testing.T) {
	repo := t.TempDir()
	writeRepoFile(t, repo, "AGENTS.md", strings.Repeat("\u00e9", 5000))
	got := RepoInstructions(repo, nil, 1024)
	if !strings.Contains(got, "[cut: the repository instructions exceed 1024 bytes]") {
		t.Fatalf("no cut mark: %q", got[len(got)-200:])
	}
	if len(got) > 1024+200 || !strings.HasSuffix(got, "\n---\n\n") {
		t.Fatalf("length %d", len(got))
	}
	if strings.ContainsRune(got, '�') {
		t.Fatal("cut inside a character")
	}
	small := t.TempDir()
	writeRepoFile(t, small, "AGENTS.md", "short")
	if strings.Contains(RepoInstructions(small, nil, 1024), "[cut") {
		t.Fatal("a short file must not be marked as cut")
	}
}

func TestRepoInstructionsNeverReadsOutsideTheCheckout(t *testing.T) {
	outer := t.TempDir()
	writeRepoFile(t, outer, "AGENTS.md", "outside secret")
	writeRepoFile(t, outer, "other/AGENTS.md", "outside secret")
	repo := filepath.Join(outer, "repo")
	writeRepoFile(t, repo, "keep.txt", "x")
	// A link to a file outside, a link to a directory outside, and changed
	// paths that climb out of the checkout.
	if err := os.Symlink(filepath.Join(outer, "AGENTS.md"), filepath.Join(repo, "AGENTS.md")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if err := os.Symlink(filepath.Join(outer, "other"), filepath.Join(repo, "linked")); err != nil {
		t.Fatal(err)
	}
	got := RepoInstructions(repo, []string{"../a.go", "../other/b.go", "/abs/c.go", "linked/d.go"}, 0)
	if got != "" {
		t.Fatalf("read outside the checkout: %q", got)
	}
}

func TestAgyPromptHoldsTheRepositoryInstructions(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.repo, "AGENTS.md", "build with make")
	writeRepoFile(t, f.repo, "pkg/AGENTS.md", "pkg rules")
	bin := fakeAgy(t, t.TempDir(), f.rec, `echo '{"status":"SUCCESS","response":"{}"}'
`)
	inv := f.inv("review this")
	inv.Files = []string{"pkg/a.go"}
	if _, err := (Agy{Bin: bin, TokenFile: agyToken(t)}).Exec(context.Background(), inv); err != nil {
		t.Fatal(err)
	}
	prompt := readFile(t, filepath.Join(f.rec, "args"))
	pre, body := strings.Index(prompt, "# Checkout location"), strings.Index(prompt, "# Repository instructions")
	rules, task := strings.Index(prompt, "build with make"), strings.Index(prompt, "review this")
	if pre != len("-p\n") || !(pre < body && body < rules && rules < task) || !strings.Contains(prompt, "## `pkg/AGENTS.md`") {
		t.Fatalf("prompt %q", prompt)
	}
}
