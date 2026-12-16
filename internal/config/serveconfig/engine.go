// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package serveconfig

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Review engine settings.
const (
	EnvEngine            = "OCR_SERVE_ENGINE"
	EnvReviewCLI         = "OCR_SERVE_REVIEW_CLI"
	EnvCodexBin          = "OCR_SERVE_CODEX_BIN"
	EnvClaudeBin         = "OCR_SERVE_CLAUDE_BIN"
	EnvCodexModel        = "OCR_SERVE_CODEX_MODEL"
	EnvClaudeModel       = "OCR_SERVE_CLAUDE_MODEL"
	EnvCodexEffort       = "OCR_SERVE_CODEX_EFFORT"
	EnvSkillDir          = "OCR_SERVE_SKILL_DIR"
	EnvCLIHome           = "OCR_SERVE_CLI_HOME"
	EnvCodexAuth         = "OCR_SERVE_CODEX_AUTH"
	EnvCodexConfig       = "OCR_SERVE_CODEX_CONFIG"
	EnvClaudeSettings    = "OCR_SERVE_CLAUDE_SETTINGS"
	EnvClaudeCredentials = "OCR_SERVE_CLAUDE_CREDENTIALS"
	EnvAgyBin            = "OCR_SERVE_AGY_BIN"
	EnvAgyToken          = "OCR_SERVE_AGY_TOKEN"
	EnvAgyModel          = "OCR_SERVE_AGY_MODEL"
	EnvAgyEffort         = "OCR_SERVE_AGY_EFFORT"
	EnvAgyGatewayURL     = "OCR_SERVE_AGY_GATEWAY_URL"

	EnvMaxInstructionBytes = "OCR_SERVE_MAX_INSTRUCTIONS_BYTES"

	EnvBatchLines       = "OCR_SERVE_BATCH_LINES"
	EnvBatchFiles       = "OCR_SERVE_BATCH_FILES"
	EnvBatchConcurrency = "OCR_SERVE_BATCH_CONCURRENCY"
)

// Review batch limits. One CLI run over a large PR reads a lot and reports
// little, so the CLI engine reviews the files in batches of this size.
const (
	DefaultBatchLines       = 1500
	DefaultBatchFiles       = 25
	DefaultBatchConcurrency = 1

	MinBatchLines       = 100
	MaxBatchLines       = 50000
	MinBatchFiles       = 1
	MaxBatchFiles       = 500
	MinBatchConcurrency = 1
	MaxBatchConcurrency = 4

	// DefaultMaxInstructionBytes caps the repository instruction text that
	// goes into an agy prompt.
	DefaultMaxInstructionBytes = 32 << 10
	MinMaxInstructionBytes     = 1 << 10
	MaxMaxInstructionBytes     = 1 << 20
)

// Engines and agent CLIs.
const (
	EngineCLI = "cli"
	EngineOCR = "ocr"

	CLICodex  = "codex"
	CLIClaude = "claude"
	// CLIAgy is the Google Antigravity CLI, accepted for reviews only.
	CLIAgy = "agy"

	DefaultEngine    = EngineCLI
	DefaultReviewCLI = CLICodex
	DefaultCodexBin  = "codex"
	DefaultClaudeBin = "claude"
	DefaultAgyBin    = "agy"
	// cliHomeName is the default CLI home directory under the data dir.
	cliHomeName = "cli-home"
)

// The model and effort values become CLI arguments and, for the effort, a
// TOML value; a tight pattern keeps them from carrying quotes or options.
var (
	modelPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/\[\]-]*$`)
	effortPattern = regexp.MustCompile(`^[a-z]+$`)
)

// AgyEfforts are the values `agy --effort` accepts.
var AgyEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// CLIConfig holds the settings of the CLI review engine, which runs an
// installed coding-agent CLI on the checkout. ReviewCLI runs reviews;
// VerifyConfig names the CLI of the fix run. Paths are absolute. A review runs the CLI once per
// batch of at most BatchFiles files and about BatchLines changed lines,
// BatchConcurrency batches at a time.
type CLIConfig struct {
	ReviewCLI      string
	CodexBin       string
	ClaudeBin      string
	CodexModel     string
	ClaudeModel    string
	CodexEffort    string
	SkillDir       string
	Home           string
	CodexAuth      string
	CodexConfig    string
	ClaudeSettings string
	// ClaudeCredentials is the host Claude Code login file. Empty when the
	// host has none, for example when Claude runs through an API key.
	ClaudeCredentials string
	AgyBin            string
	AgyToken          string
	AgyModel          string
	AgyEffort         string
	// AgyGatewayURL is the LLM gateway agy sends its model requests to.
	// It holds a key, so it is never printed or put in an error.
	AgyGatewayURL string
	// MaxInstructionBytes caps the repository instruction text (AGENTS.md
	// or CLAUDE.md, and README.md) that goes into an agy prompt.
	MaxInstructionBytes int

	BatchLines       int
	BatchFiles       int
	BatchConcurrency int
}

// Bin returns the configured executable of the named CLI.
func (c CLIConfig) Bin(name string) string {
	switch name {
	case CLIClaude:
		return c.ClaudeBin
	case CLIAgy:
		return c.AgyBin
	}
	return c.CodexBin
}

func (l *loader) engine() string {
	return l.oneOf(EnvEngine, DefaultEngine, EngineCLI, EngineOCR)
}

// claudeCredentials returns the Claude Code login file: the configured
// path, or .credentials.json next to the settings file when it exists.
func (l *loader) claudeCredentials(settings string) string {
	if v := l.absPath(EnvClaudeCredentials, ""); v != "" {
		return v
	}
	if settings == "" {
		return ""
	}
	def := filepath.Join(filepath.Dir(settings), ".credentials.json")
	if fi, err := os.Stat(def); err == nil && fi.Mode().IsRegular() {
		return def
	}
	return ""
}

func (l *loader) cli(dataDir string) CLIConfig {
	settings := l.absPath(EnvClaudeSettings, "")
	return CLIConfig{
		ReviewCLI:         l.oneOf(EnvReviewCLI, DefaultReviewCLI, CLICodex, CLIClaude, CLIAgy),
		CodexBin:          l.str(EnvCodexBin, DefaultCodexBin),
		ClaudeBin:         l.str(EnvClaudeBin, DefaultClaudeBin),
		CodexModel:        l.matching(EnvCodexModel, modelPattern),
		ClaudeModel:       l.matching(EnvClaudeModel, modelPattern),
		CodexEffort:       l.matching(EnvCodexEffort, effortPattern),
		SkillDir:          l.absPath(EnvSkillDir, ""),
		Home:              l.absPath(EnvCLIHome, filepath.Join(dataDir, cliHomeName)),
		CodexAuth:         l.absPath(EnvCodexAuth, ""),
		CodexConfig:       l.absPath(EnvCodexConfig, ""),
		ClaudeSettings:    settings,
		ClaudeCredentials: l.claudeCredentials(settings),
		AgyBin:            l.str(EnvAgyBin, DefaultAgyBin),
		AgyToken:          l.absPath(EnvAgyToken, ""),
		AgyModel:          l.matching(EnvAgyModel, modelPattern),
		AgyEffort:         l.optionalOneOf(EnvAgyEffort, AgyEfforts...),
		AgyGatewayURL:     l.secretURL(EnvAgyGatewayURL),

		MaxInstructionBytes: l.intIn(EnvMaxInstructionBytes, DefaultMaxInstructionBytes, MinMaxInstructionBytes, MaxMaxInstructionBytes),

		BatchLines:       l.intIn(EnvBatchLines, DefaultBatchLines, MinBatchLines, MaxBatchLines),
		BatchFiles:       l.intIn(EnvBatchFiles, DefaultBatchFiles, MinBatchFiles, MaxBatchFiles),
		BatchConcurrency: l.intIn(EnvBatchConcurrency, DefaultBatchConcurrency, MinBatchConcurrency, MaxBatchConcurrency),
	}
}

// secretURL reads an optional absolute http(s) URL that carries a secret,
// so a rejected value is never quoted.
func (l *loader) secretURL(key string) string {
	v := l.str(key, "")
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		l.fail("%s must be an absolute http(s) URL", key)
		return ""
	}
	return v
}

// optionalOneOf is oneOf for a setting whose empty value means unset.
func (l *loader) optionalOneOf(key string, allowed ...string) string {
	if l.str(key, "") == "" {
		return ""
	}
	return l.oneOf(key, "", allowed...)
}

func (l *loader) oneOf(key, def string, allowed ...string) string {
	v := strings.ToLower(l.str(key, def))
	for _, a := range allowed {
		if v == a {
			return v
		}
	}
	l.fail("%s must be one of %s, got %q", key, strings.Join(allowed, ", "), v)
	return def
}

func (l *loader) matching(key string, re *regexp.Regexp) string {
	v := strings.TrimSpace(l.getenv(key))
	if v != "" && !re.MatchString(v) {
		l.fail("%s has an invalid value %q", key, v)
		return ""
	}
	return v
}

// absPath requires an absolute path, so the value does not depend on the
// directory the service starts in or the one a CLI runs in.
func (l *loader) absPath(key, def string) string {
	v := l.str(key, def)
	if v != "" && !filepath.IsAbs(v) {
		l.fail("%s must be an absolute path, got %q", key, v)
		return ""
	}
	if v == "" {
		return ""
	}
	return filepath.Clean(v)
}

// requireCLI checks what the CLI engine needs: the skill directory and the
// credential file of the review CLI and the fix run CLI.
func (c *Config) requireCLI() error {
	if c.Engine != EngineCLI {
		return nil
	}
	var errs []error
	if c.CLI.SkillDir == "" {
		errs = append(errs, fmt.Errorf("%s is required when %s is %s", EnvSkillDir, EnvEngine, EngineCLI))
	}
	seen := map[string]bool{}
	uses := []struct{ env, name string }{{EnvReviewCLI, c.CLI.ReviewCLI}, {EnvVerifyCLI, c.Verify.CLI}}
	for _, use := range uses {
		if seen[use.name] {
			continue
		}
		seen[use.name] = true
		switch use.name {
		case CLICodex:
			if c.CLI.CodexAuth == "" {
				errs = append(errs, fmt.Errorf("%s is required when %s is %s", EnvCodexAuth, use.env, CLICodex))
			}
		case CLIClaude:
			if c.CLI.ClaudeSettings == "" {
				errs = append(errs, fmt.Errorf("%s is required when %s is %s", EnvClaudeSettings, use.env, CLIClaude))
			}
		case CLIAgy:
			if c.CLI.AgyToken == "" && c.CLI.AgyGatewayURL == "" {
				errs = append(errs, fmt.Errorf("%s or %s is required when %s is %s", EnvAgyToken, EnvAgyGatewayURL, use.env, CLIAgy))
			}
		}
	}
	return errors.Join(errs...)
}
