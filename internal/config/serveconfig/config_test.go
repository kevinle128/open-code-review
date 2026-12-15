// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package serveconfig

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func files(m map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		v, ok := m[p]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(v), nil
	}
}

var (
	keyOnce               sync.Once
	pkcs1PEM, pkcs8PEM    string
	ecPEM, garbagePEMText string
)

func testKeys(t *testing.T) {
	t.Helper()
	keyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		pkcs1PEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		pkcs8PEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
		ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		ecDER, err := x509.MarshalPKCS8PrivateKey(ek)
		if err != nil {
			t.Fatal(err)
		}
		ecPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}))
		garbagePEMText = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("junk")}))
	})
}

func TestLoad_Defaults(t *testing.T) {
	c, err := Load(env(nil), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := &Config{
		Addr: DefaultAddr, MaxRounds: 3, ReviewTimeout: 2 * time.Hour, FixTimeout: time.Hour,
		MaxShutdownCuts: DefaultMaxShutdownCuts, MaxReviewFiles: DefaultMaxReviewFiles, MaxReviewBytes: DefaultMaxReviewBytes,
		Workers: 2, MaxBodyBytes: 10485760, DataDir: "/data", WorkDir: "/work", BotIndicators: []string{"bot"},
		Exclude: DefaultExcludes, ReviewConcurrency: 5, BundleLines: 300,
		Engine: EngineCLI,
		CLI: CLIConfig{
			ReviewCLI: CLICodex, CodexBin: "codex", ClaudeBin: "claude", AgyBin: "agy",
			Home:       "/data/cli-home",
			BatchLines: 1500, BatchFiles: 25, BatchConcurrency: 1,
			MaxInstructionBytes: DefaultMaxInstructionBytes,
		},
		Verify: VerifyConfig{CLI: DefaultVerifyCLI},
		Sandbox: SandboxConfig{
			Mode: SandboxNone, DockerBin: "docker", Memory: "6g", CPUs: "4", AgyNetwork: NetworkBridge,
			Images: DefaultSandboxImages,
		},
		GitHubLanguage: LanguageEnglish, GitLabLanguage: LanguageVietnamese,
	}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("got %+v\nwant %+v", c, want)
	}
	if got := c.RepoDefaults(); !reflect.DeepEqual(got, RepoConfig{Enabled: true, MaxRounds: 3, Exclude: DefaultExcludes}) {
		t.Fatalf("repo defaults %+v", got)
	}
}

func TestLoad_NilFuncsUseProcessEnv(t *testing.T) {
	t.Setenv(EnvMaxRounds, "4")
	c, err := Load(nil, nil)
	if err != nil || c.MaxRounds != 4 {
		t.Fatalf("c=%+v err=%v", c, err)
	}
}

func TestLoad_Overrides(t *testing.T) {
	testKeys(t)
	c, err := Load(env(map[string]string{
		EnvAddr: "0.0.0.0:3012", EnvMaxRounds: "5", EnvReviewTimeout: "3h", EnvFixTimeout: "45m",
		EnvWorkers: "4", EnvMaxBodyBytes: "2048", EnvDataDir: "/d", EnvWorkDir: "/w",
		EnvReviewConcurrency: "12", EnvBundleLines: "450",
		EnvIgnoreRepos: "^infra/, sandbox$", EnvIgnoreAuthors: "renovate", EnvIgnoreTitles: `(?i)^\[wip\]`,
		EnvIgnoreSourceBranch: "^release/", EnvIgnoreTargetBranch: "^gh-pages$", EnvIgnoreLabels: "no-review, skip ocr",
		EnvBotIndicators: "Bot, Automation", EnvMentions: "ocr, Review.Bot_2",
		EnvGitHubAppID: "12345", EnvGitHubPrivateKey + "_FILE": "/run/key.pem", EnvGitHubWebhookSecret: "gh-secret",
		EnvGitHubAPIURL: "https://ghe.example.com/api/v3/",
		EnvGitLabURL:    "https://git.example.com/", EnvGitLabToken + "_FILE": "/run/gl", EnvGitLabWebhookSecret: " gl-secret ",
		EnvGitLabAdminToken: "admin", EnvGitLabHookURL: "https://hooks.example.com/ocr/gitlab/webhook", EnvGitLabBotUsername: "ocr-bot",
		EnvEngine: "ocr",
	}), files(map[string]string{"/run/key.pem": pkcs1PEM, "/run/gl": "glpat-x\n"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != "0.0.0.0:3012" || c.MaxRounds != 5 || c.ReviewTimeout != 3*time.Hour || c.FixTimeout != 45*time.Minute ||
		c.Workers != 4 || c.MaxBodyBytes != 2048 || c.DataDir != "/d" || c.WorkDir != "/w" ||
		c.ReviewConcurrency != 12 || c.BundleLines != 450 {
		t.Fatalf("scalars %+v", c)
	}
	if len(c.Ignore.Repos) != 2 || c.Ignore.Repos[1].String() != "sandbox$" || len(c.Ignore.Titles) != 1 ||
		!reflect.DeepEqual(c.Ignore.Labels, []string{"no-review", "skip ocr"}) {
		t.Fatalf("ignore %+v", c.Ignore)
	}
	if !reflect.DeepEqual(c.BotIndicators, []string{"bot", "automation"}) {
		t.Fatalf("bots %v", c.BotIndicators)
	}
	if !reflect.DeepEqual(c.Mentions, []string{"ocr", "Review.Bot_2"}) {
		t.Fatalf("mentions %v", c.Mentions)
	}
	if c.GitHub == nil || c.GitHub.AppID != 12345 || c.GitHub.WebhookSecret != "gh-secret" ||
		c.GitHub.APIURL != "https://ghe.example.com/api/v3" || !strings.Contains(string(c.GitHub.PrivateKeyPEM), "RSA PRIVATE KEY") {
		t.Fatalf("github %+v", c.GitHub)
	}
	wantGL := &GitLabConfig{URL: "https://git.example.com", Token: "glpat-x", WebhookSecret: "gl-secret",
		AdminToken: "admin", HookURL: "https://hooks.example.com/ocr/gitlab/webhook", BotUsername: "ocr-bot"}
	if !reflect.DeepEqual(c.GitLab, wantGL) {
		t.Fatalf("gitlab %+v", c.GitLab)
	}
	if err := c.RequireServe(); err != nil {
		t.Fatal(err)
	}
}

func TestLoad_GitHubPKCS8Key(t *testing.T) {
	testKeys(t)
	c, err := Load(env(map[string]string{EnvGitHubAppID: "1", EnvGitHubPrivateKey: pkcs8PEM, EnvGitHubWebhookSecret: "s"}), files(nil))
	if err != nil || c.GitHub.APIURL != DefaultGitHubAPIURL {
		t.Fatalf("c=%+v err=%v", c, err)
	}
}

// A key passed through a stack environment or a .env line arrives on one line
// with literal "\n" escapes; a key with real newlines must pass unchanged.
func TestLoad_GitHubKeyNewlineForms(t *testing.T) {
	testKeys(t)
	oneLine := strings.ReplaceAll(strings.TrimSpace(pkcs1PEM), "\n", `\n`)
	if strings.Contains(oneLine, "\n") {
		t.Fatal("escaped key still has a real newline")
	}
	for name, raw := range map[string]string{"escaped one line": oneLine, "real newlines": pkcs1PEM} {
		t.Run(name, func(t *testing.T) {
			c, err := Load(env(map[string]string{EnvGitHubAppID: "1", EnvGitHubPrivateKey: raw, EnvGitHubWebhookSecret: "s"}), files(nil))
			if err != nil {
				t.Fatal(err)
			}
			if got := string(c.GitHub.PrivateKeyPEM); got != strings.TrimSpace(pkcs1PEM) {
				t.Fatalf("key changed:\n%s", got)
			}
		})
	}
}

func TestUnescapePEM_KeepsBackslashWhenRealNewlinePresent(t *testing.T) {
	in := "line one\nliteral \\n stays"
	if got := unescapePEM(in); got != in {
		t.Fatalf("got %q", got)
	}
}

func TestLoad_InvalidValues(t *testing.T) {
	testKeys(t)
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"rounds too high", map[string]string{EnvMaxRounds: "11"}, EnvMaxRounds},
		{"rounds zero", map[string]string{EnvMaxRounds: "0"}, EnvMaxRounds},
		{"rounds not a number", map[string]string{EnvMaxRounds: "three"}, EnvMaxRounds},
		{"workers too high", map[string]string{EnvWorkers: "17"}, EnvWorkers},
		{"review concurrency zero", map[string]string{EnvReviewConcurrency: "0"}, EnvReviewConcurrency},
		{"review concurrency too high", map[string]string{EnvReviewConcurrency: "33"}, EnvReviewConcurrency},
		{"review concurrency not a number", map[string]string{EnvReviewConcurrency: "five"}, EnvReviewConcurrency},
		{"bundle lines too low", map[string]string{EnvBundleLines: "49"}, EnvBundleLines},
		{"bundle lines too high", map[string]string{EnvBundleLines: "5001"}, EnvBundleLines},
		{"body bytes zero", map[string]string{EnvMaxBodyBytes: "0"}, EnvMaxBodyBytes},
		{"timeout zero", map[string]string{EnvReviewTimeout: "0s"}, EnvReviewTimeout},
		{"timeout garbage", map[string]string{EnvReviewTimeout: "soon"}, EnvReviewTimeout},
		{"fix timeout zero", map[string]string{EnvFixTimeout: "0s"}, EnvFixTimeout},
		{"bad regex", map[string]string{EnvIgnoreTitles: "([a-"}, EnvIgnoreTitles},
		{"mention with at sign", map[string]string{EnvMentions: "ok, @ocr"}, EnvMentions},
		{"mention with space", map[string]string{EnvMentions: "ocr bot"}, EnvMentions},
		{"bad exclude glob", map[string]string{EnvExclude: "a/**, b/[x"}, EnvExclude},
		{"github app id", map[string]string{EnvGitHubAppID: "abc", EnvGitHubPrivateKey: pkcs1PEM, EnvGitHubWebhookSecret: "s"}, EnvGitHubAppID},
		{"github missing key", map[string]string{EnvGitHubAppID: "1", EnvGitHubWebhookSecret: "s"}, EnvGitHubPrivateKey},
		{"github missing secret", map[string]string{EnvGitHubAppID: "1", EnvGitHubPrivateKey: pkcs1PEM}, EnvGitHubWebhookSecret},
		{"github key not pem", map[string]string{EnvGitHubAppID: "1", EnvGitHubPrivateKey: "nope", EnvGitHubWebhookSecret: "s"}, "no PEM block"},
		{"github key garbage der", map[string]string{EnvGitHubAppID: "1", EnvGitHubPrivateKey: garbagePEMText, EnvGitHubWebhookSecret: "s"}, "not an RSA private key"},
		{"github key not rsa", map[string]string{EnvGitHubAppID: "1", EnvGitHubPrivateKey: ecPEM, EnvGitHubWebhookSecret: "s"}, "not an RSA private key"},
		{"github api url", map[string]string{EnvGitHubAppID: "1", EnvGitHubPrivateKey: pkcs1PEM, EnvGitHubWebhookSecret: "s", EnvGitHubAPIURL: "ftp://x"}, EnvGitHubAPIURL},
		{"gitlab url relative", map[string]string{EnvGitLabURL: "git.example.com"}, EnvGitLabURL},
		{"gitlab url with query", map[string]string{EnvGitLabURL: "https://git.example.com/?a=1"}, EnvGitLabURL},
		{"gitlab hook url", map[string]string{EnvGitLabURL: "https://git.example.com", EnvGitLabHookURL: "::"}, EnvGitLabHookURL},
		{"secret twice", map[string]string{EnvGitLabURL: "https://g", EnvGitLabToken: "a", EnvGitLabToken + "_FILE": "/x"}, "set only one of"},
		{"secret file missing", map[string]string{EnvGitLabURL: "https://g", EnvGitLabToken + "_FILE": "/missing"}, EnvGitLabToken + "_FILE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load(env(tc.env), files(nil))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("c=%+v err=%v, want error naming %q", c, err, tc.want)
			}
		})
	}
}

func TestLoad_ReportsEveryError(t *testing.T) {
	_, err := Load(env(map[string]string{EnvMaxRounds: "0", EnvWorkers: "0"}), files(nil))
	if err == nil || !strings.Contains(err.Error(), EnvMaxRounds) || !strings.Contains(err.Error(), EnvWorkers) {
		t.Fatalf("err=%v", err)
	}
}

func TestRequireServe(t *testing.T) {
	if err := (&Config{}).RequireServe(); err == nil || !strings.Contains(err.Error(), "no platform") {
		t.Fatalf("err=%v", err)
	}
	err := (&Config{GitLab: &GitLabConfig{URL: "https://g"}}).RequireServe()
	if err == nil || !strings.Contains(err.Error(), EnvGitLabToken) || !strings.Contains(err.Error(), EnvGitLabWebhookSecret) {
		t.Fatalf("err=%v", err)
	}
	if err := (&Config{GitHub: &GitHubConfig{AppID: 1}}).RequireServe(); err != nil {
		t.Fatal(err)
	}
}

func TestRequireServe_GitLabCIToken(t *testing.T) {
	if err := (&Config{GitLab: &GitLabConfig{Token: "t", CIToken: "ci"}}).RequireServe(); err != nil {
		t.Fatal(err)
	}
	if err := (&Config{GitLab: &GitLabConfig{Token: "t", WebhookSecret: "s"}}).RequireServe(); err != nil {
		t.Fatal(err)
	}
	err := (&Config{GitLab: &GitLabConfig{Token: "t"}}).RequireServe()
	if err == nil || !strings.Contains(err.Error(), EnvGitLabWebhookSecret) || !strings.Contains(err.Error(), EnvGitLabCIToken) {
		t.Fatalf("err=%v", err)
	}
	err = (&Config{GitLab: &GitLabConfig{CIToken: "ci"}}).RequireServe()
	if err == nil || !strings.Contains(err.Error(), EnvGitLabToken) {
		t.Fatalf("err=%v", err)
	}
}

func TestLoad_GitLabCITokenFile(t *testing.T) {
	c, err := Load(env(map[string]string{
		EnvGitLabURL: "https://git.example.com", EnvGitLabToken: "t",
		EnvGitLabCIToken + "_FILE": "/run/ci", EnvEngine: "ocr",
	}), files(map[string]string{"/run/ci": "ci-token\n"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.GitLab == nil || c.GitLab.CIToken != "ci-token" || c.GitLab.WebhookSecret != "" {
		t.Fatalf("gitlab %+v", c.GitLab)
	}
	if err := c.RequireServe(); err != nil {
		t.Fatal(err)
	}
}

func TestIgnoreRules_Match(t *testing.T) {
	c, err := Load(env(map[string]string{
		EnvIgnoreRepos: "^infra/", EnvIgnoreAuthors: "^renovate", EnvIgnoreTitles: `(?i)\[wip\]`,
		EnvIgnoreSourceBranch: "^release/", EnvIgnoreTargetBranch: "^gh-pages$", EnvIgnoreLabels: "no-review",
	}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		s    IgnoreSubject
		ok   bool
		rule string
	}{
		{"nothing matches", IgnoreSubject{Repo: "team/app", Author: "kevin", Title: "fix", SourceBranch: "feat/x", TargetBranch: "main", Labels: []string{"bug"}}, false, ""},
		{"repo", IgnoreSubject{Repo: "infra/terraform"}, true, "repo:^infra/"},
		{"author", IgnoreSubject{Author: "renovate[bot]"}, true, "author:^renovate"},
		{"title anywhere", IgnoreSubject{Title: "Draft [WIP] change"}, true, `title:(?i)\[wip\]`},
		{"source branch", IgnoreSubject{SourceBranch: "release/1.2"}, true, "source_branch:^release/"},
		{"target branch", IgnoreSubject{TargetBranch: "gh-pages"}, true, "target_branch:^gh-pages$"},
		{"label exact", IgnoreSubject{Labels: []string{"x", "no-review"}}, true, "label:no-review"},
		{"label not partial", IgnoreSubject{Labels: []string{"no-review-needed"}}, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, rule := c.Ignore.Match(tc.s)
			if ok != tc.ok || rule != tc.rule {
				t.Fatalf("got %v %q want %v %q", ok, rule, tc.ok, tc.rule)
			}
		})
	}
}

func TestIgnoreRules_GitLabTargetBranches(t *testing.T) {
	c, err := Load(env(map[string]string{EnvGitLabTargetBranch: "^dev$"}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		s    IgnoreSubject
		ok   bool
		rule string
	}{
		{"gitlab to dev", IgnoreSubject{GitLab: true, TargetBranch: "dev"}, false, ""},
		{"gitlab to main", IgnoreSubject{GitLab: true, TargetBranch: "main"}, true, "gitlab_target_branch:main"},
		{"gitlab to develop", IgnoreSubject{GitLab: true, TargetBranch: "develop"}, true, "gitlab_target_branch:develop"},
		{"gitlab without target, as for a command", IgnoreSubject{GitLab: true, Repo: "team/app"}, false, ""},
		{"github to main", IgnoreSubject{TargetBranch: "main"}, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, rule := c.Ignore.Match(tc.s)
			if ok != tc.ok || rule != tc.rule {
				t.Fatalf("got %v %q want %v %q", ok, rule, tc.ok, tc.rule)
			}
		})
	}
}

func TestIgnoreRules_EmptyValueNeverMatches(t *testing.T) {
	c, err := Load(env(map[string]string{EnvIgnoreTitles: ".*"}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := c.Ignore.Match(IgnoreSubject{}); ok {
		t.Fatal("empty title matched")
	}
}

func TestSecretFileReadError(t *testing.T) {
	boom := errors.New("permission denied")
	_, err := Load(env(map[string]string{EnvGitLabURL: "https://g", EnvGitLabWebhookSecret + "_FILE": "/s"}),
		func(string) ([]byte, error) { return nil, boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err=%v", err)
	}
}

func TestLoad_ReviewLimitBounds(t *testing.T) {
	c, err := Load(env(map[string]string{EnvReviewConcurrency: "32", EnvBundleLines: "50"}), files(nil))
	if err != nil || c.ReviewConcurrency != 32 || c.BundleLines != 50 {
		t.Fatalf("upper concurrency, lower bundle: c=%+v err=%v", c, err)
	}
	c, err = Load(env(map[string]string{EnvReviewConcurrency: "1", EnvBundleLines: "5000"}), files(nil))
	if err != nil || c.ReviewConcurrency != 1 || c.BundleLines != 5000 {
		t.Fatalf("lower concurrency, upper bundle: c=%+v err=%v", c, err)
	}
}

func TestLoad_Languages(t *testing.T) {
	c, err := Load(env(nil), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHubLanguage != LanguageEnglish || c.GitLabLanguage != LanguageVietnamese {
		t.Fatalf("defaults %q %q", c.GitHubLanguage, c.GitLabLanguage)
	}
	c, err = Load(env(map[string]string{EnvGitHubLanguage: " vietnamese ", EnvGitLabLanguage: "ENGLISH"}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHubLanguage != LanguageVietnamese || c.GitLabLanguage != LanguageEnglish {
		t.Fatalf("set %q %q", c.GitHubLanguage, c.GitLabLanguage)
	}
	if LocaleOf(c.GitHubLanguage) != "vi" || LocaleOf(c.GitLabLanguage) != "en" || LocaleOf("French") != "" {
		t.Fatal("locale mapping")
	}
	_, err = Load(env(map[string]string{EnvGitLabLanguage: "French"}), files(nil))
	if err == nil || !strings.Contains(err.Error(), EnvGitLabLanguage+" must be one of English, Vietnamese") {
		t.Fatalf("unknown language: %v", err)
	}
}

func TestLoad_AdminListener(t *testing.T) {
	c, err := Load(env(map[string]string{EnvAdminAddr: "100.88.18.71:3013", EnvAdminToken: "tok"}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminAddr != "100.88.18.71:3013" || c.AdminToken != "tok" {
		t.Fatalf("admin %q %q", c.AdminAddr, c.AdminToken)
	}
	c, err = Load(env(map[string]string{EnvAdminToken + "_FILE": "/run/admin"}), files(map[string]string{"/run/admin": "from-file\n"}))
	if err != nil || c.AdminToken != "from-file" || c.AdminAddr != "" {
		t.Fatalf("file token %+v %v", c, err)
	}
	secret := "admin-secret-value"
	for name, e := range map[string]map[string]string{
		"no host":       {EnvAdminAddr: ":3013", EnvAdminToken: secret},
		"no port":       {EnvAdminAddr: "100.88.18.71", EnvAdminToken: secret},
		"same listener": {EnvAdminAddr: DefaultAddr, EnvAdminToken: secret},
		"bad port":      {EnvAdminAddr: "127.0.0.1:x", EnvAdminToken: secret},
	} {
		if _, err := Load(env(e), files(nil)); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: error quotes a secret", name)
		}
	}
}
