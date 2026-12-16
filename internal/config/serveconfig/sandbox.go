// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package serveconfig

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

// Sandbox settings of the CLI engine.
const (
	EnvSandbox            = "OCR_SERVE_SANDBOX"
	EnvDockerBin          = "OCR_SERVE_DOCKER_BIN"
	EnvSandboxMemory      = "OCR_SERVE_SANDBOX_MEMORY"
	EnvSandboxCPUs        = "OCR_SERVE_SANDBOX_CPUS"
	EnvSandboxCodexDir    = "OCR_SERVE_SANDBOX_CODEX_DIR"
	EnvSandboxClaudeDir   = "OCR_SERVE_SANDBOX_CLAUDE_DIR"
	EnvSandboxAgyDir      = "OCR_SERVE_SANDBOX_AGY_DIR"
	EnvSandboxImagePrefix = "OCR_SERVE_SANDBOX_IMAGE_"
	EnvSandboxAddHosts    = "OCR_SERVE_SANDBOX_ADD_HOSTS"
	EnvSandboxAgyNetwork  = "OCR_SERVE_SANDBOX_AGY_NETWORK"

	EnvSandboxProxy         = "OCR_SERVE_SANDBOX_PROXY"
	EnvSandboxProxyCA       = "OCR_SERVE_SANDBOX_PROXY_CA"
	EnvSandboxProxyCABundle = "OCR_SERVE_SANDBOX_PROXY_CA_BUNDLE"
)

// Sandbox modes.
const (
	SandboxNone   = "none"
	SandboxDocker = "docker"

	DefaultSandbox       = SandboxNone
	DefaultDockerBin     = "docker"
	DefaultSandboxMemory = "6g"
	DefaultSandboxCPUs   = "4"
)

// Docker networks of the agy sandbox.
const (
	NetworkBridge = "bridge"
	NetworkHost   = "host"

	DefaultSandboxAgyNetwork = NetworkBridge
)

// Toolchain kinds of a sandbox image, in the order the image detection
// prefers them when a checkout matches several.
const (
	ImageGo      = "GO"
	ImageDotnet  = "DOTNET"
	ImageRust    = "RUST"
	ImageJava    = "JAVA"
	ImageNode    = "NODE"
	ImagePython  = "PYTHON"
	ImageDefault = "DEFAULT"
)

// DefaultSandboxImages are Debian (glibc) images: the Claude Code binary
// links against glibc and does not start on Alpine.
var DefaultSandboxImages = map[string]string{
	ImageGo:      "golang:1-bookworm",
	ImageDotnet:  "mcr.microsoft.com/dotnet/sdk:9.0",
	ImageRust:    "rust:1-bookworm",
	ImageJava:    "maven:3-eclipse-temurin-17",
	ImageNode:    "node:22-bookworm",
	ImagePython:  "python:3.12-bookworm",
	ImageDefault: "buildpack-deps:bookworm",
}

// The memory and CPU values and the image references become docker
// arguments; tight patterns keep options and shell text out of them.
var (
	memoryPattern = regexp.MustCompile(`^[0-9]+[bkmgBKMG]?$`)
	cpusPattern   = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	imagePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*$`)
	// host:ip for docker --add-host; the ip may be IPv4 or IPv6.
	addHostPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*:[0-9A-Fa-f.:]+$`)
)

// SandboxConfig holds how each CLI run is isolated. Mode SandboxNone runs
// the CLI as a child process of the service; SandboxDocker runs it in a
// throwaway container. CodexDir, ClaudeDir and AgyDir are the install directories
// mounted into the container; empty means the directory of the resolved
// binary. Images maps each toolchain kind to its image.
type SandboxConfig struct {
	Mode      string
	DockerBin string
	Memory    string
	CPUs      string
	CodexDir  string
	ClaudeDir string
	AgyDir    string
	Images    map[string]string
	// AddHosts are host:ip pairs added to /etc/hosts in the container. A
	// name that the host resolves through a private DNS (Tailscale MagicDNS)
	// can resolve to another address through the public DNS a container
	// uses, so endpoints such as an LLM proxy on the tailnet need them.
	AddHosts []string
	// AgyNetwork is the docker network of agy containers: NetworkBridge, or
	// NetworkHost when the LLM gateway is reachable only from the host
	// network. Other CLIs always use the bridge.
	AgyNetwork string
	// Proxy is the local HTTPS forward proxy every CLI process sends its
	// provider traffic through. It may carry a caller name in its user
	// part, so errors name the setting and never quote it. ProxyCA is the
	// proxy CA certificate; ProxyCABundle is the system roots plus that CA,
	// for CLIs that replace their roots with one file.
	Proxy         string
	ProxyCA       string
	ProxyCABundle string
}

func (l *loader) sandbox() SandboxConfig {
	s := SandboxConfig{
		Mode:      l.oneOf(EnvSandbox, DefaultSandbox, SandboxNone, SandboxDocker),
		DockerBin: l.str(EnvDockerBin, DefaultDockerBin),
		Memory:    l.pattern(EnvSandboxMemory, DefaultSandboxMemory, memoryPattern),
		CPUs:      l.pattern(EnvSandboxCPUs, DefaultSandboxCPUs, cpusPattern),
		CodexDir:  l.absPath(EnvSandboxCodexDir, ""),
		ClaudeDir: l.absPath(EnvSandboxClaudeDir, ""),
		AgyDir:    l.absPath(EnvSandboxAgyDir, ""),
		Images:    make(map[string]string, len(DefaultSandboxImages)),

		AgyNetwork: l.oneOf(EnvSandboxAgyNetwork, DefaultSandboxAgyNetwork, NetworkBridge, NetworkHost),

		Proxy:         l.loopbackProxy(EnvSandboxProxy),
		ProxyCA:       l.absPath(EnvSandboxProxyCA, ""),
		ProxyCABundle: l.absPath(EnvSandboxProxyCABundle, ""),
	}
	if s.Proxy != "" {
		for _, k := range []struct{ env, val string }{{EnvSandboxProxyCA, s.ProxyCA}, {EnvSandboxProxyCABundle, s.ProxyCABundle}} {
			if k.val == "" {
				l.fail("%s is required when %s is set", k.env, EnvSandboxProxy)
			}
		}
	}
	for _, h := range splitList(l.getenv(EnvSandboxAddHosts)) {
		if !addHostPattern.MatchString(h) {
			l.fail("%s has an invalid entry %q, want host:ip", EnvSandboxAddHosts, h)
			continue
		}
		s.AddHosts = append(s.AddHosts, h)
	}
	for kind, def := range DefaultSandboxImages {
		s.Images[kind] = l.pattern(EnvSandboxImagePrefix+kind, def, imagePattern)
	}
	return s
}

// loopbackProxy reads an optional http proxy URL on a loopback host with a
// port: the proxy runs on the service host, and the container reaches it
// through the host network.
func (l *loader) loopbackProxy(key string) string {
	v := l.str(key, "")
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "http" || u.Port() == "" {
		l.fail("%s must be an http URL with a port", key)
		return ""
	}
	if h := u.Hostname(); h != "localhost" && (net.ParseIP(h) == nil || !net.ParseIP(h).IsLoopback()) {
		l.fail("%s must name a loopback host", key)
		return ""
	}
	return v
}

// pattern returns the value of key, or def when it is empty, and fails
// when the value does not match re.
func (l *loader) pattern(key, def string, re *regexp.Regexp) string {
	v := l.str(key, def)
	if !re.MatchString(v) {
		l.fail("%s has an invalid value %q", key, v)
		return def
	}
	return v
}

// requireSandbox checks the paths that become bind mounts: the docker
// --mount option is comma-separated, so a path with a comma cannot be
// mounted.
func (c *Config) requireSandbox() error {
	if c.Engine != EngineCLI || c.Sandbox.Mode != SandboxDocker {
		return nil
	}
	for _, p := range []struct{ env, path string }{
		{EnvDataDir, c.DataDir}, {EnvWorkDir, c.WorkDir}, {EnvCLIHome, c.CLI.Home},
		{EnvSkillDir, c.CLI.SkillDir}, {EnvCodexAuth, c.CLI.CodexAuth},
		{EnvClaudeSettings, c.CLI.ClaudeSettings}, {EnvClaudeCredentials, c.CLI.ClaudeCredentials}, {EnvAgyToken, c.CLI.AgyToken},
		{EnvSandboxCodexDir, c.Sandbox.CodexDir}, {EnvSandboxClaudeDir, c.Sandbox.ClaudeDir},
		{EnvSandboxAgyDir, c.Sandbox.AgyDir},
		{EnvSandboxProxyCA, c.Sandbox.ProxyCA}, {EnvSandboxProxyCABundle, c.Sandbox.ProxyCABundle},
	} {
		if strings.Contains(p.path, ",") {
			return fmt.Errorf("%s must not contain a comma with %s=%s, got %q", p.env, EnvSandbox, SandboxDocker, p.path)
		}
	}
	return nil
}
