//go:build !windows

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alibaba/open-code-review/internal/config/serveconfig"
	"github.com/alibaba/open-code-review/internal/serve/agentcli"
	"github.com/alibaba/open-code-review/internal/serve/clireview"
	"github.com/alibaba/open-code-review/internal/serve/forge"
	"github.com/alibaba/open-code-review/internal/serve/review"
)

// noLLMEnv clears the OCR LLM settings: the CLI engine must not need them.
func noLLMEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"OCR_LLM_URL", "OCR_LLM_TOKEN", "OCR_LLM_MODEL", "OCR_LLM_PROTOCOL"} {
		t.Setenv(k, "")
	}
}

func commitFiles(t *testing.T, dir string, files map[string]string, msg string) string {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	retryTestGit(t, dir, "add", ".")
	retryTestGit(t, dir, "commit", "-q", "-m", msg)
	return serveGitOut(t, dir, "rev-parse", "HEAD")
}

func testSelector(t *testing.T) serveSelector {
	t.Helper()
	return serveSelector{ocr: testServeReviewer(t)}
}

func TestServeSelectorAppliesTheServeFilters(t *testing.T) {
	writeServeAppConfig(t, `{"language": "Vietnamese"}`)
	noLLMEnv(t)
	repo := newServeRepo(t)
	big := strings.Repeat("  \"k\": 1,\n", serveconfig.MaxDataChangedLines+1)
	head := commitFiles(t, repo.dir, map[string]string{
		"a_test.go":         "package p\n\nfunc TestA() {}\n",
		"pkg/testdata/x.go": "package x\n",
		"data/big.json":     "{\n" + big + "}\n",
		"docs/notes.go":     "package docs\n",
		"node_modules/x.js": "x\n",
	}, "more files")

	sel, err := testSelector(t).Select(context.Background(), review.Request{
		RepoDir: repo.dir, From: repo.base, To: head, Excludes: []string{"docs/**"}, Background: "Payments.",
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(sel.Paths)
	if strings.Join(sel.Paths, ",") != "a.go,a_test.go" {
		t.Fatalf("paths %v", sel.Paths)
	}
	if len(sel.Lines) != 2 || sel.Lines["a_test.go"] != 3 || sel.Lines["a.go"] < 1 {
		t.Fatalf("lines %v", sel.Lines)
	}
	if sel.Skipped["large_data"] != 1 || sel.Skipped["default_path"] != 1 || sel.Skipped["user_exclude"] != 1 ||
		sel.Skipped["provider_directory"] != 0 {
		t.Fatalf("skipped %v", sel.Skipped)
	}
	if sel.Base != repo.base || sel.Head != head || sel.Language != "Vietnamese" ||
		!strings.HasPrefix(sel.Background, "Payments.") || !strings.Contains(sel.Background, "in Vietnamese") {
		t.Fatalf("selection %+v", sel)
	}
}

func TestServeSelectorUsesMergeBaseAndCommitParent(t *testing.T) {
	writeServeAppConfig(t, `{"language": "English"}`)
	noLLMEnv(t)
	repo := newServeRepo(t)
	retryTestGit(t, repo.dir, "checkout", "-q", "-b", "feature", repo.head)
	retryTestGit(t, repo.dir, "checkout", "-q", "main")
	retryTestGit(t, repo.dir, "reset", "-q", "--hard", repo.base)
	tip := commitFiles(t, repo.dir, map[string]string{"b.go": "package p\n"}, "main moves on")
	retryTestGit(t, repo.dir, "checkout", "-q", "feature")

	sel, err := testSelector(t).Select(context.Background(), review.Request{RepoDir: repo.dir, From: tip, To: repo.head})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Base != repo.base || strings.Join(sel.Paths, ",") != "a.go" || sel.Language != "English" || sel.Background != "" {
		t.Fatalf("range selection %+v", sel)
	}
	sel, err = testSelector(t).Select(context.Background(), review.Request{RepoDir: repo.dir, Commit: repo.head})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Base != repo.base || sel.Head != repo.head {
		t.Fatalf("commit selection %+v", sel)
	}
}

func TestServeSelectorErrors(t *testing.T) {
	writeServeAppConfig(t, `{"language": "Vietnamese"}`)
	noLLMEnv(t)
	repo := newServeRepo(t)
	if _, err := testSelector(t).Select(context.Background(), review.Request{RepoDir: repo.dir}); err == nil {
		t.Fatal("a request without a range was accepted")
	}
	if _, err := testSelector(t).Select(context.Background(), review.Request{
		RepoDir: repo.dir, From: strings.Repeat("1", 40), To: repo.head,
	}); err == nil {
		t.Fatal("an unknown base was accepted")
	}
	retryTestGit(t, repo.dir, "checkout", "-q", "--orphan", "unrelated")
	orphan := commitFiles(t, repo.dir, map[string]string{"z.go": "package z\n"}, "unrelated")
	_, err := testSelector(t).Select(context.Background(), review.Request{RepoDir: repo.dir, From: orphan, To: repo.head})
	if err == nil || !strings.Contains(err.Error(), "resolve the review range") {
		t.Fatalf("unrelated histories: %v", err)
	}
}

func TestServeSelectorDefaultsTheLanguage(t *testing.T) {
	writeServeAppConfig(t, `{}`)
	noLLMEnv(t)
	repo := newServeRepo(t)
	sel, err := testSelector(t).Select(context.Background(), review.Request{RepoDir: repo.dir, From: repo.base, To: repo.head})
	if err != nil || sel.Language != defaultServeLanguage {
		t.Fatalf("selection %+v err %v", sel, err)
	}
}

func TestServeSelectorTakesTheRequestLanguage(t *testing.T) {
	writeServeAppConfig(t, `{"language": "Vietnamese"}`)
	noLLMEnv(t)
	repo := newServeRepo(t)
	sel, err := testSelector(t).Select(context.Background(), review.Request{RepoDir: repo.dir, From: repo.base, To: repo.head, Language: " English "})
	if err != nil || sel.Language != "English" {
		t.Fatalf("selection %+v err %v", sel, err)
	}
	writeServeAppConfig(t, `{"language": "Vietnamese", "mcp_servers": {"x": {"type": "stdio", "command": "true"}}}`)
	if _, err := serveLanguage("English"); err == nil || !strings.Contains(err.Error(), "mcp_servers") {
		t.Fatalf("a request language must not skip the MCP check: %v", err)
	}
}

// cliEngineConfig is a CLI engine configuration with a fake codex that
// answers with the content of answer.
func cliEngineConfig(t *testing.T, answer string) *serveconfig.Config {
	t.Helper()
	dir := t.TempDir()
	answerFile := filepath.Join(dir, "answer.json")
	if err := os.WriteFile(answerFile, []byte(answer), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "codex")
	script := "#!/bin/sh\ncat >/dev/null\nout=\"\"; prev=\"\"\n" +
		"for a in \"$@\"; do if [ \"$prev\" = \"-o\" ]; then out=\"$a\"; fi; prev=\"$a\"; done\n" +
		"cp " + answerFile + " \"$out\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(dir, "skills-root")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(skillDir, clireview.SkillFile)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, clireview.SkillFile), []byte("# skill\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(dir, "auth.json")
	settings := filepath.Join(dir, "settings.json")
	for _, f := range []string{auth, settings} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &serveconfig.Config{
		Engine: serveconfig.EngineCLI, ReviewConcurrency: 1, BundleLines: 300,
		CLI: serveconfig.CLIConfig{
			ReviewCLI: serveconfig.CLICodex, CodexBin: bin, ClaudeBin: bin, SkillDir: skillDir,
			Home: filepath.Join(dir, "cli-home"), CodexAuth: auth, ClaudeSettings: settings,
			BatchLines: 900, BatchFiles: 12, BatchConcurrency: 2,
		},
		Verify: serveconfig.VerifyConfig{CLI: serveconfig.CLIClaude},
	}
}

func TestBuildServeReviewerRunsTheCLIEngine(t *testing.T) {
	writeServeAppConfig(t, `{"language": "Vietnamese"}`)
	noLLMEnv(t)
	repo := newServeRepo(t)
	cfg := cliEngineConfig(t, `{"summary": "ok", "findings": [
 {"path": "a.go", "line": 4, "end_line": null, "severity": "medium", "category": "maintainability",
  "title": "Magic number", "body": "Name the constant.", "suggestion": null}]}`)
	stale := filepath.Join(cfg.CLI.Home, "run-stale")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}

	rev, fixer, err := buildServeEngines(context.Background(), cfg, os.Getenv, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cr, ok := rev.(*clireview.Reviewer); !ok || cr.Batching != (clireview.Batching{Lines: 900, Files: 12, Concurrency: 2}) {
		t.Fatalf("reviewer %+v", rev)
	}
	fx, ok := fixer.(*clireview.Fixer)
	if !ok || fx.Language != "Vietnamese" || fx.SkillDir != cfg.CLI.SkillDir {
		t.Fatalf("fixer %+v", fixer)
	}
	if c, ok := fx.CLI.(agentcli.Claude); !ok || c.SettingsFile != cfg.CLI.ClaudeSettings {
		t.Fatalf("fix cli %+v", fx.CLI)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale run dir not swept")
	}
	pr := forge.PR{Ref: forge.PRRef{Platform: forge.GitHub, Repo: "acme/app", Number: 3}, BaseSHA: repo.base, HeadSHA: repo.head}
	res, err := rev.Review(context.Background(), review.Request{RepoDir: repo.dir, From: repo.base, To: repo.head, PR: pr})
	if err != nil {
		t.Fatal(err)
	}
	if res.Terminal != review.TerminalComplete || res.Base != repo.base || res.Coverage.Total != 1 || res.Coverage.Reviewed != 1 ||
		len(res.Findings) != 1 || res.Findings[0].StartLine != 4 || res.Findings[0].Category != "maintainability" {
		t.Fatalf("result %+v", res)
	}

	res, err = rev.Review(context.Background(), review.Request{RepoDir: repo.dir, From: repo.base, To: repo.head,
		Excludes: []string{"*.go"}, PR: pr})
	if err != nil || res.Terminal != review.TerminalSkipped || res.Coverage.Skipped["user_exclude"] != 1 {
		t.Fatalf("excluded change: %+v %v", res, err)
	}
	if entries, _ := os.ReadDir(cfg.CLI.Home); len(entries) != 0 {
		t.Fatalf("run dirs left: %v", entries)
	}
}

// useFakeAgy makes agy the review CLI of cfg, with a fake agy that prints
// a SUCCESS result whose structured output is answer, and a token file.
func useFakeAgy(t *testing.T, cfg *serveconfig.Config, answer string) {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "out.json")
	if err := os.WriteFile(out, []byte(`{"status":"SUCCESS","response":"","structured_output":`+answer+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat "+out+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	tok := filepath.Join(dir, "antigravity-oauth-token")
	if err := os.WriteFile(tok, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.CLI.ReviewCLI, cfg.CLI.AgyBin, cfg.CLI.AgyToken = serveconfig.CLIAgy, bin, tok
	cfg.CLI.AgyModel, cfg.CLI.AgyEffort = "gemini-4-hydrogen-high", "high"
}

func TestBuildServeReviewerRunsAgy(t *testing.T) {
	writeServeAppConfig(t, `{"language": "Vietnamese"}`)
	noLLMEnv(t)
	repo := newServeRepo(t)
	cfg := cliEngineConfig(t, "{}")
	useFakeAgy(t, cfg, `{"summary": "ok", "findings": [
 {"path": "a.go", "line": 4, "end_line": null, "severity": "low", "category": "maintainability",
  "title": "Name", "body": "Rename it.", "suggestion": null}]}`)
	rev, fixer, err := buildServeEngines(context.Background(), cfg, os.Getenv, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := rev.(*clireview.Reviewer).CLI.(agentcli.Agy)
	if !ok || a.Model != "gemini-4-hydrogen-high" || a.Effort != "high" || a.TokenFile != cfg.CLI.AgyToken || a.Sandbox != nil {
		t.Fatalf("agy cli %+v", rev.(*clireview.Reviewer).CLI)
	}
	if _, ok := fixer.(*clireview.Fixer).CLI.(agentcli.Claude); !ok {
		t.Fatalf("fix cli %+v", fixer.(*clireview.Fixer).CLI)
	}
	pr := forge.PR{Ref: forge.PRRef{Platform: forge.GitHub, Repo: "acme/app", Number: 3}, BaseSHA: repo.base, HeadSHA: repo.head}
	res, err := rev.Review(context.Background(), review.Request{RepoDir: repo.dir, From: repo.base, To: repo.head, PR: pr})
	if err != nil {
		t.Fatal(err)
	}
	if res.Terminal != review.TerminalComplete || len(res.Findings) != 1 || res.Findings[0].StartLine != 4 {
		t.Fatalf("result %+v", res)
	}
	if _, err := buildAgentCLI(cfg.CLI, cfg.Sandbox, nil, "aider"); err == nil || !strings.Contains(err.Error(), "unknown agent cli") {
		t.Fatalf("unknown cli: %v", err)
	}
}

// TestBuildServeFixerUsesTheVerifySettings builds the fix run CLI from
// the verify settings: its model replaces the CLI model, and unset it keeps
// that CLI's own model.
func TestBuildServeFixerUsesTheVerifySettings(t *testing.T) {
	cfg := cliEngineConfig(t, "{}")
	cfg.CLI.ClaudeModel = "sonnet"
	cfg.Verify.Model = "opus"
	rev, fixer, err := buildServeEngines(context.Background(), cfg, os.Getenv, nil)
	if err != nil {
		t.Fatal(err)
	}
	fx := fixer.(*clireview.Fixer)
	if c, ok := fx.CLI.(agentcli.Claude); !ok || c.Model != "opus" || fx.Language == "" {
		t.Fatalf("fix cli %+v", fx)
	}
	if c := rev.(*clireview.Reviewer).CLI.(agentcli.Codex); c.Model != "" {
		t.Fatalf("the verify model reached the review cli: %+v", c)
	}
	cfg.Verify.Model = ""
	cli, err := buildFixCLI(cfg.CLI, cfg.Verify, cfg.Sandbox, nil)
	if err != nil || cli.(agentcli.Claude).Model != "sonnet" {
		t.Fatalf("an unset verify model must keep the claude model: %+v %v", cli, err)
	}
}

func TestBuildServeReviewerPicksTheEngine(t *testing.T) {
	cfg := cliEngineConfig(t, "{}")
	cfg.Engine = serveconfig.EngineOCR
	rev, fixer, err := buildServeEngines(context.Background(), cfg, os.Getenv, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rev.(serveReviewer); !ok || fixer != nil {
		t.Fatalf("ocr engine built %T and fixer %v", rev, fixer)
	}

	cfg = cliEngineConfig(t, "{}")
	cfg.CLI.ReviewCLI = serveconfig.CLIClaude
	cfg.CLI.ClaudeModel = "sonnet"
	cfg.Verify.CLI = serveconfig.CLICodex
	cfg.CLI.CodexEffort = "high"
	rev, fixer, err = buildServeEngines(context.Background(), cfg, os.Getenv, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := fixer.(*clireview.Fixer).CLI.(agentcli.Codex); !ok || c.Effort != "high" || c.AuthFile != cfg.CLI.CodexAuth {
		t.Fatalf("codex fix cli %+v", fixer.(*clireview.Fixer).CLI)
	}
	cr, ok := rev.(*clireview.Reviewer)
	if !ok {
		t.Fatalf("cli engine built %T", rev)
	}
	if c, ok := cr.CLI.(agentcli.Claude); !ok || c.Model != "sonnet" || c.SettingsFile != cfg.CLI.ClaudeSettings {
		t.Fatalf("claude cli %+v", cr.CLI)
	}
}

func TestBuildServeReviewerChecks(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		edit func(*serveconfig.Config)
		want string
	}{
		{"codex missing", func(c *serveconfig.Config) { c.CLI.CodexBin = "/no/such/codex" }, serveconfig.EnvCodexBin},
		{"claude missing", func(c *serveconfig.Config) {
			c.CLI.ReviewCLI = serveconfig.CLIClaude
			c.CLI.ClaudeBin = "no-such-claude-binary"
		}, serveconfig.EnvClaudeBin},
		{"skill missing", func(c *serveconfig.Config) { c.CLI.SkillDir = t.TempDir() }, serveconfig.EnvSkillDir + ": review skill"},
		{"codex auth missing", func(c *serveconfig.Config) { c.CLI.CodexAuth = "/no/auth.json" }, serveconfig.EnvCodexAuth},
		{"codex config missing", func(c *serveconfig.Config) { c.CLI.CodexConfig = "/no/config.toml" }, serveconfig.EnvCodexConfig},
		{"codex auth is a dir", func(c *serveconfig.Config) { c.CLI.CodexAuth = t.TempDir() }, "is a directory"},
		{"claude settings missing", func(c *serveconfig.Config) {
			c.CLI.ReviewCLI = serveconfig.CLIClaude
			c.CLI.ClaudeSettings = "/no/settings.json"
		}, serveconfig.EnvClaudeSettings},
		{"home unusable", func(c *serveconfig.Config) { c.CLI.Home = filepath.Join(notADir, "home") }, serveconfig.EnvCLIHome},
		{"agy missing", func(c *serveconfig.Config) {
			useFakeAgy(t, c, "{}")
			c.CLI.AgyBin = "no-such-agy-binary"
		}, serveconfig.EnvAgyBin},
		{"agy token missing", func(c *serveconfig.Config) {
			useFakeAgy(t, c, "{}")
			c.CLI.AgyToken = "/no/antigravity-oauth-token"
		}, serveconfig.EnvAgyToken},
		{"fix claude missing", func(c *serveconfig.Config) { c.CLI.ClaudeBin = "no-such-claude-binary" }, "fix cli (" + serveconfig.EnvVerifyCLI + "): " + serveconfig.EnvClaudeBin},
		{"fix claude settings missing", func(c *serveconfig.Config) { c.CLI.ClaudeSettings = "/no/settings.json" }, "fix cli (" + serveconfig.EnvVerifyCLI + "): " + serveconfig.EnvClaudeSettings},
		{"fix codex missing", func(c *serveconfig.Config) {
			c.CLI.ReviewCLI = serveconfig.CLIClaude
			c.CLI.CodexBin = "no-such-codex-binary"
			c.Verify = serveconfig.VerifyConfig{CLI: serveconfig.CLICodex}
		}, "fix cli (" + serveconfig.EnvVerifyCLI + "): " + serveconfig.EnvCodexBin},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cliEngineConfig(t, "{}")
			tc.edit(cfg)
			_, _, err := buildServeEngines(context.Background(), cfg, os.Getenv, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func TestEngineName(t *testing.T) {
	if got := engineName(&serveconfig.Config{Engine: serveconfig.EngineOCR}); got != "ocr" {
		t.Fatal(got)
	}
	cfg := &serveconfig.Config{Engine: serveconfig.EngineCLI, CLI: serveconfig.CLIConfig{ReviewCLI: serveconfig.CLIClaude}}
	if got := engineName(cfg); got != "cli/claude" {
		t.Fatal(got)
	}
	cfg.Verify.CLI = serveconfig.CLICodex
	if got := fixCLIName(cfg); got != "codex" {
		t.Fatal(got)
	}
	if got := fixCLIName(&serveconfig.Config{Engine: serveconfig.EngineOCR}); got != "none" {
		t.Fatal(got)
	}
}

func TestBuildServeReviewerRunsAgyThroughAGatewayWithoutAToken(t *testing.T) {
	writeServeAppConfig(t, `{"language": "Vietnamese"}`)
	noLLMEnv(t)
	cfg := cliEngineConfig(t, "{}")
	useFakeAgy(t, cfg, "{}")
	cfg.CLI.AgyToken, cfg.CLI.AgyGatewayURL = "", "https://gw.example/k"
	rev, _, err := buildServeEngines(context.Background(), cfg, os.Getenv, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := rev.(*clireview.Reviewer).CLI.(agentcli.Agy)
	if !ok || a.TokenFile != "" || a.GatewayURL != cfg.CLI.AgyGatewayURL {
		t.Fatalf("agy cli %+v", rev.(*clireview.Reviewer).CLI)
	}
}

func TestBuildAgentCLIUsesHostNetworkOnlyForAgy(t *testing.T) {
	dir := t.TempDir()
	script := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cred := filepath.Join(dir, "cred")
	if err := os.WriteFile(cred, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := serveconfig.CLIConfig{CodexBin: script("codex"), CodexAuth: cred, AgyBin: script("agy"), AgyGatewayURL: "https://gw.example/k"}
	sc := serveconfig.SandboxConfig{AgyNetwork: serveconfig.NetworkHost}
	sb := &agentcli.Sandbox{}
	agy, err := buildAgentCLI(c, sc, sb, serveconfig.CLIAgy)
	if err != nil {
		t.Fatal(err)
	}
	if n := agy.(agentcli.Agy).Sandbox.Network; n != "host" {
		t.Fatalf("agy network %q", n)
	}
	codex, err := buildAgentCLI(c, sc, sb, serveconfig.CLICodex)
	if err != nil {
		t.Fatal(err)
	}
	if n := codex.(agentcli.Codex).Sandbox.Network; n != "" {
		t.Fatalf("codex network %q", n)
	}
	sc.AgyNetwork = serveconfig.NetworkBridge
	agy, err = buildAgentCLI(c, sc, sb, serveconfig.CLIAgy)
	if err != nil {
		t.Fatal(err)
	}
	if n := agy.(agentcli.Agy).Sandbox.Network; n != "bridge" {
		t.Fatalf("agy default network %q", n)
	}
}

func TestBuildAgentCLIProxy(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cred := write("cred", 0o600)
	ca, bundle := write("ca.pem", 0o600), write("ca-bundle.pem", 0o600)
	c := serveconfig.CLIConfig{CodexBin: write("codex", 0o700), CodexAuth: cred, AgyBin: write("agy", 0o700), AgyGatewayURL: "https://gw.example/k"}
	sc := serveconfig.SandboxConfig{AgyNetwork: serveconfig.NetworkBridge,
		Proxy: "http://ocr:x@127.0.0.1:18463", ProxyCA: ca, ProxyCABundle: bundle}
	for _, name := range []string{serveconfig.CLICodex, serveconfig.CLIAgy} {
		cli, err := buildAgentCLI(c, sc, &agentcli.Sandbox{}, name)
		if err != nil {
			t.Fatal(err)
		}
		var sb *agentcli.Sandbox
		var p agentcli.Proxy
		switch v := cli.(type) {
		case agentcli.Codex:
			sb, p = v.Sandbox, v.Proxy
		case agentcli.Agy:
			sb, p = v.Sandbox, v.Proxy
		}
		if sb.Network != "host" || p.URL != sc.Proxy || p.CA != ca || p.CABundle != bundle {
			t.Fatalf("%s: network %q proxy %+v", name, sb.Network, p)
		}
		mounted := map[string]bool{}
		for _, m := range sb.Mounts {
			mounted[m.Path] = m.ReadOnly
		}
		if !mounted[ca] || !mounted[bundle] {
			t.Fatalf("%s: CA files are not mounted read-only: %v", name, sb.Mounts)
		}
	}
	// Without a sandbox the proxy still reaches the CLI.
	cli, err := buildAgentCLI(c, sc, nil, serveconfig.CLICodex)
	if err != nil || cli.(agentcli.Codex).Proxy.URL != sc.Proxy {
		t.Fatalf("no sandbox: %v", err)
	}
	// Unset proxy leaves the sandbox as before.
	sc.Proxy = ""
	cli, err = buildAgentCLI(c, sc, &agentcli.Sandbox{}, serveconfig.CLICodex)
	if err != nil || cli.(agentcli.Codex).Sandbox.Network != "" || len(cli.(agentcli.Codex).Sandbox.Mounts) != 2 {
		t.Fatalf("unset proxy: %v %+v", err, cli.(agentcli.Codex).Sandbox)
	}
	sc.Proxy, sc.ProxyCA = "http://127.0.0.1:1", filepath.Join(dir, "missing.pem")
	if _, err := buildAgentCLI(c, sc, nil, serveconfig.CLICodex); err == nil || !strings.Contains(err.Error(), serveconfig.EnvSandboxProxyCA) {
		t.Fatalf("missing CA: %v", err)
	}
	sc.ProxyCA, sc.ProxyCABundle = ca, filepath.Join(dir, "missing.pem")
	if _, err := buildAgentCLI(c, sc, nil, serveconfig.CLICodex); err == nil || !strings.Contains(err.Error(), serveconfig.EnvSandboxProxyCABundle) {
		t.Fatalf("missing bundle: %v", err)
	}
}
