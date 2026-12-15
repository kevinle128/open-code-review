// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

// Package serveconfig loads the settings of the `ocr serve` webhook service
// from the environment and merges per-repository overrides.
package serveconfig

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
)

// Environment variable names.
const (
	EnvAddr                = "OCR_SERVE_ADDR"
	EnvAdminAddr           = "OCR_SERVE_ADMIN_ADDR"
	EnvAdminToken          = "OCR_SERVE_ADMIN_TOKEN"
	EnvMaxRounds           = "OCR_SERVE_MAX_ROUNDS"
	EnvWorkers             = "OCR_SERVE_WORKERS"
	EnvReviewTimeout       = "OCR_SERVE_REVIEW_TIMEOUT"
	EnvFixTimeout          = "OCR_SERVE_FIX_TIMEOUT"
	EnvMaxShutdownCuts     = "OCR_SERVE_MAX_SHUTDOWN_CUTS"
	EnvMaxReviewFiles      = "OCR_SERVE_MAX_REVIEW_FILES"
	EnvMaxReviewBytes      = "OCR_SERVE_MAX_REVIEW_BYTES"
	EnvReviewConcurrency   = "OCR_SERVE_REVIEW_CONCURRENCY"
	EnvBundleLines         = "OCR_SERVE_BUNDLE_LINES"
	EnvMaxBodyBytes        = "OCR_SERVE_MAX_BODY_BYTES"
	EnvDataDir             = "OCR_SERVE_DATA_DIR"
	EnvWorkDir             = "OCR_SERVE_WORK_DIR"
	EnvIgnoreRepos         = "OCR_SERVE_IGNORE_REPOS"
	EnvIgnoreAuthors       = "OCR_SERVE_IGNORE_AUTHORS"
	EnvExclude             = "OCR_SERVE_EXCLUDE"
	EnvIgnoreTitles        = "OCR_SERVE_IGNORE_TITLES"
	EnvIgnoreSourceBranch  = "OCR_SERVE_IGNORE_SOURCE_BRANCHES"
	EnvIgnoreTargetBranch  = "OCR_SERVE_IGNORE_TARGET_BRANCHES"
	EnvIgnoreLabels        = "OCR_SERVE_IGNORE_LABELS"
	EnvGitLabTargetBranch  = "OCR_SERVE_GITLAB_TARGET_BRANCHES"
	EnvGitLabAfterReview   = "OCR_SERVE_GITLAB_AFTER_REVIEW_JOBS"
	EnvBotIndicators       = "OCR_SERVE_BOT_INDICATORS"
	EnvMentions            = "OCR_SERVE_MENTIONS"
	EnvGitHubAppID         = "OCR_SERVE_GITHUB_APP_ID"
	EnvGitHubPrivateKey    = "OCR_SERVE_GITHUB_PRIVATE_KEY"
	EnvGitHubWebhookSecret = "OCR_SERVE_GITHUB_WEBHOOK_SECRET"
	EnvGitHubAPIURL        = "OCR_SERVE_GITHUB_API_URL"
	EnvGitLabURL           = "OCR_SERVE_GITLAB_URL"
	EnvGitLabToken         = "OCR_SERVE_GITLAB_TOKEN"
	EnvGitLabWebhookSecret = "OCR_SERVE_GITLAB_WEBHOOK_SECRET"
	EnvGitLabCIToken       = "OCR_SERVE_GITLAB_CI_TOKEN"
	EnvGitLabAdminToken    = "OCR_SERVE_GITLAB_ADMIN_TOKEN"
	EnvGitLabHookURL       = "OCR_SERVE_GITLAB_HOOK_URL"
	EnvGitLabBotUsername   = "OCR_SERVE_GITLAB_BOT_USERNAME"
)

// Defaults and bounds.
const (
	DefaultAddr            = "127.0.0.1:3012"
	DefaultMaxRounds       = 3
	DefaultWorkers         = 2
	DefaultReviewTimeout   = 2 * time.Hour
	DefaultFixTimeout      = time.Hour
	DefaultMaxShutdownCuts = 5
	// DefaultMaxReviewFiles is well above a source change (a serve batch holds
	// about 25 files) and well below a generated tree of thousands of files.
	DefaultMaxReviewFiles = 300
	// DefaultMaxReviewBytes is the unified-diff size of a large source change.
	// A generated or minified tree is larger than this and is not reviewed.
	DefaultMaxReviewBytes = 8 << 20
	DefaultMaxBodyBytes   = 10 << 20
	// DefaultDataDir and DefaultWorkDir apply only when HOME is not set;
	// otherwise the directories default to ~/ocr-review/data and
	// ~/ocr-review/work.
	DefaultDataDir      = "/data"
	DefaultWorkDir      = "/work"
	DefaultGitHubAPIURL = "https://api.github.com"

	// DefaultReviewConcurrency is lower than the `ocr review` default of 8:
	// several reviews run at the same time against one LLM endpoint.
	DefaultReviewConcurrency = 5
	// DefaultBundleLines is higher than the template value of 200, so more
	// small PRs go to one review instead of one review per file.
	DefaultBundleLines = 300

	MinRounds            = 1
	MaxRounds            = 10
	MinWorkers           = 1
	MaxWorkers           = 16
	MaxBodyBytesHigh     = 100 << 20
	MinReviewConcurrency = 1
	MaxReviewConcurrency = 32
	MinBundleLines       = 50
	MaxBundleLines       = 5000
	MinShutdownCuts      = 1
	MaxShutdownCuts      = 100
	MinReviewFiles       = 1
	MaxReviewFiles       = 100000
	MinReviewBytes       = 1
	MaxReviewBytes       = 1 << 30
)

// Config is the global service configuration.
type Config struct {
	Addr      string
	MaxRounds int
	// ReviewTimeout bounds the part of a round up to the end of the review;
	// FixTimeout bounds the fix run, its commit and push, which start only
	// after the review. A long review therefore cannot use up the time of
	// the fix. Each limit is wall-clock time from the moment that stage
	// first started, including time the process was down, so a restart does
	// not give the stage a fresh limit. Time spent waiting for a worker
	// before the stage first starts does not count.
	ReviewTimeout time.Duration
	FixTimeout    time.Duration
	// MaxShutdownCuts is how many times a shutdown may cut one round before
	// the next start fails it. A newer build resets the count, so a deploy
	// does not inherit a crash loop of the previous build.
	MaxShutdownCuts int
	// MaxReviewFiles and MaxReviewBytes bound a review after the file filter.
	// A change past either one is not reviewed.
	MaxReviewFiles int
	MaxReviewBytes int64
	Workers        int
	MaxBodyBytes   int64
	// ReviewConcurrency is the number of LLM subtasks one review runs at the
	// same time.
	ReviewConcurrency int
	// BundleLines replaces the template GROUPING_BUNDLE_LINE_THRESHOLD for
	// serve reviews: a change set with fewer files than the grouping minimum
	// and fewer changed lines than this is reviewed as one group.
	BundleLines int
	DataDir     string
	WorkDir     string
	// AdminAddr is the listener of the subscription API; empty turns the API
	// off. It is never the public listener, which never serves those routes.
	// AdminToken is the bearer token of the API; without it the routes answer
	// 503.
	AdminAddr     string
	AdminToken    string
	Ignore        IgnoreRules
	BotIndicators []string
	// Mentions are extra names users may tag the bot with to run a command,
	// on top of the GitHub App slug and the GitLab bot username.
	Mentions []string
	Exclude  []string // DefaultExcludes, then OCR_SERVE_EXCLUDE

	// Engine picks the review engine: EngineCLI runs an agent CLI, EngineOCR
	// the in-process OCR review.
	Engine  string
	CLI     CLIConfig
	Verify  VerifyConfig
	Sandbox SandboxConfig

	GitHub *GitHubConfig // nil = disabled
	GitLab *GitLabConfig // nil = disabled

	// GitHubLanguage and GitLabLanguage are the output languages of the
	// PRs of each platform, one of the Language constants.
	GitHubLanguage string
	GitLabLanguage string
}

// GitHubConfig holds the GitHub App settings.
type GitHubConfig struct {
	AppID         int64
	PrivateKeyPEM []byte
	WebhookSecret string
	APIURL        string
}

// GitLabConfig holds the GitLab settings. AdminToken and HookURL are used
// only by the hook registration command; the admin token is passed per
// invocation and never kept in the service environment. The service also
// uses BotUsername to know its own notes and the name users tag.
type GitLabConfig struct {
	URL           string
	Token         string
	WebhookSecret string
	// CIToken authenticates POST /gitlab/ci-trigger. It is independent of
	// the webhook secret: a deployment can enable either route, or both.
	CIToken     string
	AdminToken  string
	HookURL     string
	BotUsername string
	// AfterReviewJobs names the manual merge request jobs that the service
	// starts when the review passes, such as the unit tests.
	AfterReviewJobs []string
}

// IgnoreRules skip automatic reviews. Patterns are RE2 and match anywhere in
// the value, as pr-agent's re.search did; labels match exactly.
type IgnoreRules struct {
	Repos          []*regexp.Regexp
	Authors        []*regexp.Regexp
	Titles         []*regexp.Regexp
	SourceBranches []*regexp.Regexp
	TargetBranches []*regexp.Regexp
	Labels         []string
	// GitLabTargetBranches is an allow list: when it is set, a GitLab merge
	// request whose target branch matches none of the patterns is ignored.
	GitLabTargetBranches []*regexp.Regexp
}

// IgnoreSubject is the PR data that ignore rules look at.
type IgnoreSubject struct {
	Repo         string
	Author       string
	Title        string
	SourceBranch string
	TargetBranch string
	Labels       []string
	GitLab       bool
}

// Match reports whether a rule matches s and names it as "<field>:<rule>".
// Empty values never match, so a payload without a title is not ignored by a
// title rule such as ".*".
func (r IgnoreRules) Match(s IgnoreSubject) (bool, string) {
	checks := []struct {
		field string
		res   []*regexp.Regexp
		value string
	}{
		{"repo", r.Repos, s.Repo},
		{"author", r.Authors, s.Author},
		{"title", r.Titles, s.Title},
		{"source_branch", r.SourceBranches, s.SourceBranch},
		{"target_branch", r.TargetBranches, s.TargetBranch},
	}
	for _, c := range checks {
		if c.value == "" {
			continue
		}
		for _, re := range c.res {
			if re.MatchString(c.value) {
				return true, c.field + ":" + re.String()
			}
		}
	}
	for _, want := range r.Labels {
		for _, have := range s.Labels {
			if have == want {
				return true, "label:" + want
			}
		}
	}
	if s.GitLab && s.TargetBranch != "" && len(r.GitLabTargetBranches) > 0 && !matchesAny(r.GitLabTargetBranches, s.TargetBranch) {
		return true, "gitlab_target_branch:" + s.TargetBranch
	}
	return false, ""
}

func matchesAny(res []*regexp.Regexp, v string) bool {
	for _, re := range res {
		if re.MatchString(v) {
			return true
		}
	}
	return false
}

// Load reads the configuration. getenv and readFile are injected for tests;
// nil means os.Getenv and os.ReadFile. Secrets also accept a "<NAME>_FILE"
// variable that points to a file holding the value.
//
// GitHub is enabled by OCR_SERVE_GITHUB_APP_ID and then needs a private key
// and a webhook secret. GitLab is enabled by OCR_SERVE_GITLAB_URL; its token
// and either the webhook secret or the CI trigger token are checked by
// RequireServe because the hook command can run a dry run without them.
func Load(getenv func(string) string, readFile func(string) ([]byte, error)) (*Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if readFile == nil {
		readFile = os.ReadFile
	}
	l := loader{getenv: getenv, readFile: readFile}
	c := &Config{
		Addr:            l.str(EnvAddr, DefaultAddr),
		MaxRounds:       l.intIn(EnvMaxRounds, DefaultMaxRounds, MinRounds, MaxRounds),
		ReviewTimeout:   l.duration(EnvReviewTimeout, DefaultReviewTimeout),
		FixTimeout:      l.duration(EnvFixTimeout, DefaultFixTimeout),
		MaxShutdownCuts: l.intIn(EnvMaxShutdownCuts, DefaultMaxShutdownCuts, MinShutdownCuts, MaxShutdownCuts),
		MaxReviewFiles:  l.intIn(EnvMaxReviewFiles, DefaultMaxReviewFiles, MinReviewFiles, MaxReviewFiles),
		MaxReviewBytes:  int64(l.intIn(EnvMaxReviewBytes, DefaultMaxReviewBytes, MinReviewBytes, MaxReviewBytes)),
		Workers:         l.intIn(EnvWorkers, DefaultWorkers, MinWorkers, MaxWorkers),
		MaxBodyBytes:    int64(l.intIn(EnvMaxBodyBytes, DefaultMaxBodyBytes, 1, MaxBodyBytesHigh)),
		ReviewConcurrency: l.intIn(EnvReviewConcurrency, DefaultReviewConcurrency,
			MinReviewConcurrency, MaxReviewConcurrency),
		BundleLines: l.intIn(EnvBundleLines, DefaultBundleLines, MinBundleLines, MaxBundleLines),
		DataDir:     l.dir(EnvDataDir, "data", DefaultDataDir),
		WorkDir:     l.dir(EnvWorkDir, "work", DefaultWorkDir),
		Ignore: IgnoreRules{
			Repos:          l.regexps(EnvIgnoreRepos),
			Authors:        l.regexps(EnvIgnoreAuthors),
			Titles:         l.regexps(EnvIgnoreTitles),
			SourceBranches: l.regexps(EnvIgnoreSourceBranch),
			TargetBranches: l.regexps(EnvIgnoreTargetBranch),
			Labels:         splitList(getenv(EnvIgnoreLabels)),

			GitLabTargetBranches: l.regexps(EnvGitLabTargetBranch),
		},
		BotIndicators: l.botIndicators(),
		Mentions:      l.mentions(),
		Exclude:       l.excludes(),
		Engine:        l.engine(),

		GitHubLanguage: l.language(EnvGitHubLanguage, DefaultGitHubLanguage),
		GitLabLanguage: l.language(EnvGitLabLanguage, DefaultGitLabLanguage),
	}
	c.AdminAddr = l.adminAddr(c.Addr)
	c.AdminToken = l.secret(EnvAdminToken)
	c.CLI = l.cli(c.DataDir)
	c.Verify = l.verify()
	c.Sandbox = l.sandbox()
	c.GitHub = l.github()
	c.GitLab = l.gitlab()
	if err := errors.Join(l.errs...); err != nil {
		return nil, err
	}
	return c, nil
}

// RequireServe checks what the webhook service needs on top of Load: at
// least one platform, the GitLab token and either a webhook secret or a CI
// trigger token when GitLab is enabled, and the CLI engine settings when
// that engine is selected.
func (c *Config) RequireServe() error {
	if c.GitHub == nil && c.GitLab == nil {
		return fmt.Errorf("no platform enabled: set %s or %s", EnvGitHubAppID, EnvGitLabURL)
	}
	var errs []error
	if err := c.requireCLI(); err != nil {
		errs = append(errs, err)
	}
	if err := c.requireSandbox(); err != nil {
		errs = append(errs, err)
	}
	if c.GitLab != nil {
		if c.GitLab.Token == "" {
			errs = append(errs, fmt.Errorf("%s is required when %s is set", EnvGitLabToken, EnvGitLabURL))
		}
		if c.GitLab.WebhookSecret == "" && c.GitLab.CIToken == "" {
			errs = append(errs, fmt.Errorf("%s or %s is required when %s is set", EnvGitLabWebhookSecret, EnvGitLabCIToken, EnvGitLabURL))
		}
	}
	return errors.Join(errs...)
}

type loader struct {
	getenv   func(string) string
	readFile func(string) ([]byte, error)
	errs     []error
}

func (l *loader) fail(format string, args ...any) {
	l.errs = append(l.errs, fmt.Errorf(format, args...))
}

func (l *loader) str(key, def string) string {
	if v := strings.TrimSpace(l.getenv(key)); v != "" {
		return v
	}
	return def
}

// dir returns the directory in key as an absolute path. Unset, it is
// ~/ocr-review/<name> when HOME is set, so a service on a host keeps its
// files under the service user's home, and fallback otherwise; the image
// sets both directories explicitly.
func (l *loader) dir(key, name, fallback string) string {
	v := l.str(key, "")
	if v == "" {
		home := strings.TrimSpace(l.getenv("HOME"))
		if home == "" || !filepath.IsAbs(home) {
			return fallback
		}
		return filepath.Join(home, "ocr-review", name)
	}
	abs, err := filepath.Abs(v)
	if err != nil {
		l.fail("%s: %v", key, err)
		return v
	}
	return abs
}

func (l *loader) intIn(key string, def, lo, hi int) int {
	v := strings.TrimSpace(l.getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		l.fail("%s must be an integer in %d..%d, got %q", key, lo, hi, v)
		return def
	}
	return n
}

func (l *loader) duration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(l.getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		l.fail("%s must be a positive duration such as 2m, got %q", key, v)
		return def
	}
	return d
}

// regexps splits a comma-separated list, so a pattern cannot contain a comma.
func (l *loader) regexps(key string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range splitList(l.getenv(key)) {
		re, err := regexp.Compile(p)
		if err != nil {
			l.fail("%s: invalid pattern %q: %v", key, p, err)
			continue
		}
		out = append(out, re)
	}
	return out
}

// excludes appends the comma-separated OCR_SERVE_EXCLUDE globs to the
// defaults, so a glob cannot contain a comma.
func (l *loader) excludes() []string {
	out := slices.Clone(DefaultExcludes)
	for _, g := range splitList(l.getenv(EnvExclude)) {
		if !doublestar.ValidatePattern(g) {
			l.fail("%s: invalid glob %q", EnvExclude, g)
			continue
		}
		out = append(out, g)
	}
	return out
}

func (l *loader) botIndicators() []string {
	raw := l.getenv(EnvBotIndicators)
	if strings.TrimSpace(raw) == "" {
		return []string{"bot"}
	}
	var out []string
	for _, s := range splitList(raw) {
		out = append(out, strings.ToLower(s))
	}
	return out
}

var mentionRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func (l *loader) mentions() []string {
	var out []string
	for _, s := range splitList(l.getenv(EnvMentions)) {
		if !mentionRE.MatchString(s) {
			l.fail("%s: invalid name %q (use letters, digits, '-', '_' and '.', without '@')", EnvMentions, s)
			continue
		}
		out = append(out, s)
	}
	return out
}

// secret reads key or key_FILE. Setting both is an error so an operator never
// wonders which one is in force. Surrounding whitespace, typically the
// trailing newline of a secret file, is dropped.
func (l *loader) secret(key string) string {
	direct := l.getenv(key)
	path := strings.TrimSpace(l.getenv(key + "_FILE"))
	switch {
	case direct != "" && path != "":
		l.fail("set only one of %s and %s_FILE", key, key)
		return ""
	case path != "":
		b, err := l.readFile(path)
		if err != nil {
			l.fail("%s_FILE: %w", key, err)
			return ""
		}
		return strings.TrimSpace(string(b))
	default:
		return strings.TrimSpace(direct)
	}
}

func (l *loader) github() *GitHubConfig {
	rawID := strings.TrimSpace(l.getenv(EnvGitHubAppID))
	if rawID == "" {
		return nil
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		l.fail("%s must be a positive integer, got %q", EnvGitHubAppID, rawID)
	}
	g := &GitHubConfig{
		AppID:         id,
		PrivateKeyPEM: []byte(unescapePEM(l.secret(EnvGitHubPrivateKey))),
		WebhookSecret: l.secret(EnvGitHubWebhookSecret),
		APIURL:        l.baseURL(EnvGitHubAPIURL, DefaultGitHubAPIURL),
	}
	if len(g.PrivateKeyPEM) == 0 {
		l.fail("%s or %s_FILE is required when %s is set", EnvGitHubPrivateKey, EnvGitHubPrivateKey, EnvGitHubAppID)
	} else if err := checkRSAKey(g.PrivateKeyPEM); err != nil {
		l.fail("%s: %v", EnvGitHubPrivateKey, err)
	}
	if g.WebhookSecret == "" {
		l.fail("%s is required when %s is set", EnvGitHubWebhookSecret, EnvGitHubAppID)
	}
	return g
}

func (l *loader) gitlab() *GitLabConfig {
	if strings.TrimSpace(l.getenv(EnvGitLabURL)) == "" {
		return nil
	}
	g := &GitLabConfig{
		URL:           l.baseURL(EnvGitLabURL, ""),
		Token:         l.secret(EnvGitLabToken),
		WebhookSecret: l.secret(EnvGitLabWebhookSecret),
		CIToken:       l.secret(EnvGitLabCIToken),
		AdminToken:    l.secret(EnvGitLabAdminToken),
		BotUsername:   strings.TrimSpace(l.getenv(EnvGitLabBotUsername)),

		AfterReviewJobs: splitList(l.getenv(EnvGitLabAfterReview)),
	}
	if strings.TrimSpace(l.getenv(EnvGitLabHookURL)) != "" {
		g.HookURL = l.baseURL(EnvGitLabHookURL, "")
	}
	return g
}

// baseURL accepts an absolute http(s) URL without query or fragment and
// drops a trailing slash so callers can append paths.
func (l *loader) baseURL(key, def string) string {
	raw := l.str(key, def)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		l.fail("%s must be an absolute http(s) URL without query, got %q", key, raw)
		return raw
	}
	return strings.TrimRight(raw, "/")
}

// unescapePEM turns a key given on one line with literal "\n" escapes back
// into PEM. Stack environments and .env lines cannot hold real newlines, so
// that is the only way to pass the key without a file. A value that already
// has a real newline is left as is.
func unescapePEM(v string) string {
	if strings.Contains(v, "\n") || !strings.Contains(v, `\n`) {
		return v
	}
	return strings.ReplaceAll(v, `\n`, "\n")
}

// checkRSAKey fails early on a key the App JWT signer could not use.
func checkRSAKey(pemBytes []byte) error {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return errors.New("no PEM block found")
	}
	if _, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return nil
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return fmt.Errorf("not an RSA private key: %w", err)
	}
	if _, ok := key.(*rsa.PrivateKey); !ok {
		return errors.New("not an RSA private key")
	}
	return nil
}

func splitList(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// RepoDefaults is the per-repository configuration before serve.json applies.
func (c *Config) RepoDefaults() RepoConfig {
	return RepoConfig{Enabled: true, MaxRounds: c.MaxRounds, Exclude: slices.Clone(c.Exclude)}
}

// adminAddr reads the optional admin listener address. It needs a host and a
// port and must differ from the public address.
func (l *loader) adminAddr(public string) string {
	v := strings.TrimSpace(l.getenv(EnvAdminAddr))
	if v == "" {
		return ""
	}
	// An empty host would bind every interface, which the admin API must not.
	if host, port, err := net.SplitHostPort(v); err != nil || host == "" || port == "" {
		l.fail("%s must be host:port", EnvAdminAddr)
		return ""
	} else if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
		l.fail("%s must have a port from 1 to 65535", EnvAdminAddr)
		return ""
	}
	if v == public {
		l.fail("%s must differ from %s", EnvAdminAddr, EnvAddr)
		return ""
	}
	return v
}
