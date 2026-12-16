// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package serveconfig

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoad_SandboxSettings(t *testing.T) {
	c, err := Load(env(map[string]string{
		EnvSandbox:                          "Docker",
		EnvDockerBin:                        "/usr/local/bin/docker",
		EnvSandboxMemory:                    "8G",
		EnvSandboxCPUs:                      "2.5",
		EnvSandboxCodexDir:                  "/opt/codex/",
		EnvSandboxClaudeDir:                 "/opt/claude",
		EnvSandboxAgyDir:                    "/opt/agy/",
		EnvSandboxImagePrefix + ImageGo:     "golang:1.26-bookworm",
		EnvSandboxImagePrefix + ImageNode:   "registry.example.com/node@sha256:abc",
		EnvSandboxImagePrefix + ImageRust:   "",
		EnvSandboxImagePrefix + ImageDotnet: "mcr.microsoft.com/dotnet/sdk:10.0",
	}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := SandboxConfig{
		Mode: SandboxDocker, DockerBin: "/usr/local/bin/docker", Memory: "8G", CPUs: "2.5",
		CodexDir: "/opt/codex", ClaudeDir: "/opt/claude", AgyDir: "/opt/agy", AgyNetwork: NetworkBridge,
		Images: map[string]string{
			ImageGo:      "golang:1.26-bookworm",
			ImageDotnet:  "mcr.microsoft.com/dotnet/sdk:10.0",
			ImageRust:    DefaultSandboxImages[ImageRust],
			ImageJava:    DefaultSandboxImages[ImageJava],
			ImageNode:    "registry.example.com/node@sha256:abc",
			ImagePython:  DefaultSandboxImages[ImagePython],
			ImageDefault: DefaultSandboxImages[ImageDefault],
		},
	}
	if !reflect.DeepEqual(c.Sandbox, want) {
		t.Fatalf("sandbox %+v", c.Sandbox)
	}
}

func TestLoad_InvalidSandboxSettings(t *testing.T) {
	cases := map[string]string{
		EnvSandbox:                          "podman",
		EnvSandboxMemory:                    "6 GB",
		EnvSandboxCPUs:                      "--privileged",
		EnvSandboxCodexDir:                  "relative/codex",
		EnvSandboxAgyDir:                    "relative/agy",
		EnvSandboxImagePrefix + ImagePython: "-v /:/host",
	}
	for key, val := range cases {
		t.Run(key, func(t *testing.T) {
			_, err := Load(env(map[string]string{key: val}), files(nil))
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func TestLoad_DirsDefaultUnderHome(t *testing.T) {
	c, err := Load(env(map[string]string{"HOME": "/home/svc"}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "/home/svc/ocr-review/data" || c.WorkDir != "/home/svc/ocr-review/work" ||
		c.CLI.Home != "/home/svc/ocr-review/data/cli-home" {
		t.Fatalf("data %q work %q cli home %q", c.DataDir, c.WorkDir, c.CLI.Home)
	}
	c, err = Load(env(map[string]string{"HOME": "relative"}), files(nil))
	if err != nil || c.DataDir != DefaultDataDir || c.WorkDir != DefaultWorkDir {
		t.Fatalf("relative HOME: %+v %v", c, err)
	}
}

func TestLoad_RelativeDirsBecomeAbsolute(t *testing.T) {
	c, err := Load(env(map[string]string{EnvDataDir: "state", EnvWorkDir: "./slots"}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(c.DataDir) || filepath.Base(c.DataDir) != "state" ||
		!filepath.IsAbs(c.WorkDir) || filepath.Base(c.WorkDir) != "slots" {
		t.Fatalf("data %q work %q", c.DataDir, c.WorkDir)
	}
}

func TestRequireServe_SandboxRejectsCommaPaths(t *testing.T) {
	base := map[string]string{
		EnvGitLabURL: "https://git.example.com", EnvGitLabToken: "t", EnvGitLabWebhookSecret: "s",
		EnvSkillDir: "/skills", EnvCodexAuth: "/codex/auth.json", EnvClaudeSettings: "/claude/settings.json",
		EnvSandbox: SandboxDocker, EnvDataDir: "/srv/a,b",
	}
	c, err := Load(env(base), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RequireServe(); err == nil || !strings.Contains(err.Error(), EnvDataDir) {
		t.Fatalf("err %v", err)
	}
	base[EnvSandbox] = SandboxNone
	if c, err = Load(env(base), files(nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.RequireServe(); err != nil {
		t.Fatalf("none sandbox: %v", err)
	}
	base[EnvSandbox], base[EnvEngine] = SandboxDocker, EngineOCR
	if c, err = Load(env(base), files(nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.RequireServe(); err != nil {
		t.Fatalf("ocr engine: %v", err)
	}
	delete(base, EnvEngine)
	base[EnvDataDir], base[EnvReviewCLI], base[EnvAgyToken] = "/srv/data", CLIAgy, "/agy/a,b/token"
	if c, err = Load(env(base), files(nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.RequireServe(); err == nil || !strings.Contains(err.Error(), EnvAgyToken) {
		t.Fatalf("agy token: %v", err)
	}
	base[EnvReviewCLI], base[EnvAgyToken], base[EnvClaudeCredentials] = CLIClaude, "", "/claude/a,b/login.json"
	if c, err = Load(env(base), files(nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.RequireServe(); err == nil || !strings.Contains(err.Error(), EnvClaudeCredentials) {
		t.Fatalf("claude login: %v", err)
	}
}

func TestSandboxAddHosts(t *testing.T) {
	l := &loader{getenv: func(k string) string {
		if k == EnvSandboxAddHosts {
			return "vtc.example.ts.net:100.88.18.71, v6.example:fd7a::1"
		}
		return ""
	}}
	s := l.sandbox()
	if len(l.errs) != 0 {
		t.Fatalf("errors: %v", l.errs)
	}
	want := []string{"vtc.example.ts.net:100.88.18.71", "v6.example:fd7a::1"}
	if strings.Join(s.AddHosts, " ") != strings.Join(want, " ") {
		t.Fatalf("got %v", s.AddHosts)
	}
	bad := &loader{getenv: func(k string) string {
		if k == EnvSandboxAddHosts {
			return "--privileged"
		}
		return ""
	}}
	if bad.sandbox(); len(bad.errs) == 0 {
		t.Fatal("want an error for an invalid entry")
	}
}

func TestSandboxAgyNetwork(t *testing.T) {
	load := func(v string) (SandboxConfig, []error) {
		l := &loader{getenv: func(k string) string {
			if k == EnvSandboxAgyNetwork {
				return v
			}
			return ""
		}}
		s := l.sandbox()
		return s, l.errs
	}
	for _, tc := range []struct{ in, want string }{{"", NetworkBridge}, {"bridge", NetworkBridge}, {"host", NetworkHost}} {
		s, errs := load(tc.in)
		if len(errs) != 0 || s.AgyNetwork != tc.want {
			t.Fatalf("%q: got %q, errors %v", tc.in, s.AgyNetwork, errs)
		}
	}
	if _, errs := load("none"); len(errs) == 0 {
		t.Fatal("want an error for an invalid network")
	}
}

func TestLoad_SandboxProxy(t *testing.T) {
	base := map[string]string{
		EnvSandboxProxy: "http://ocr:x@127.0.0.1:18463", EnvSandboxProxyCA: "/ca/ca.pem", EnvSandboxProxyCABundle: "/ca/ca-bundle.pem",
	}
	c, err := Load(env(base), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Sandbox.Proxy != base[EnvSandboxProxy] || c.Sandbox.ProxyCA != "/ca/ca.pem" || c.Sandbox.ProxyCABundle != "/ca/ca-bundle.pem" {
		t.Fatalf("proxy %+v", c.Sandbox)
	}
	for _, u := range []string{"http://localhost:1", "http://[::1]:1", "http://127.1.2.3:9"} {
		base[EnvSandboxProxy] = u
		if _, err := Load(env(base), files(nil)); err != nil {
			t.Fatalf("%s: %v", u, err)
		}
	}
}

func TestLoad_InvalidSandboxProxy(t *testing.T) {
	ca := map[string]string{EnvSandboxProxyCA: "/ca/ca.pem", EnvSandboxProxyCABundle: "/ca/b.pem"}
	with := func(kv map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range ca {
			m[k] = v
		}
		for k, v := range kv {
			m[k] = v
		}
		return m
	}
	cases := map[string]map[string]string{
		EnvSandboxProxy:         with(map[string]string{EnvSandboxProxy: "https://127.0.0.1:1"}),
		EnvSandboxProxyCA:       {EnvSandboxProxy: "http://127.0.0.1:1", EnvSandboxProxyCABundle: "/ca/b.pem"},
		EnvSandboxProxyCABundle: {EnvSandboxProxy: "http://127.0.0.1:1", EnvSandboxProxyCA: "/ca/ca.pem"},
	}
	for _, bad := range []string{"http://proxy.example:1", "http://127.0.0.1", "127.0.0.1:1"} {
		cases[EnvSandboxProxy+" "+bad] = with(map[string]string{EnvSandboxProxy: bad})
	}
	cases[EnvSandboxProxyCA+" relative"] = with(map[string]string{EnvSandboxProxy: "http://127.0.0.1:1", EnvSandboxProxyCA: "ca.pem"})
	for name, vars := range cases {
		t.Run(name, func(t *testing.T) {
			key, _, _ := strings.Cut(name, " ")
			_, err := Load(env(vars), files(nil))
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("err %v", err)
			}
		})
	}
	// The URL may carry a caller name, so it stays out of the error.
	_, err := Load(env(with(map[string]string{EnvSandboxProxy: "http://secretname:x@proxy.example:1"})), files(nil))
	if err == nil || strings.Contains(err.Error(), "secretname") {
		t.Fatalf("err %v", err)
	}
}

func TestRequireServe_SandboxRejectsCommaProxyPaths(t *testing.T) {
	base := map[string]string{
		EnvGitLabURL: "https://git.example.com", EnvGitLabToken: "t", EnvGitLabWebhookSecret: "s",
		EnvSkillDir: "/skills", EnvCodexAuth: "/codex/auth.json", EnvClaudeSettings: "/claude/settings.json",
		EnvSandbox: SandboxDocker, EnvSandboxProxy: "http://127.0.0.1:1",
		EnvSandboxProxyCA: "/ca,x/ca.pem", EnvSandboxProxyCABundle: "/ca/b.pem",
	}
	c, err := Load(env(base), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RequireServe(); err == nil || !strings.Contains(err.Error(), EnvSandboxProxyCA) {
		t.Fatalf("err %v", err)
	}
}
