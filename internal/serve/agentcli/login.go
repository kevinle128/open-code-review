// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package agentcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// loginName is the file name Claude Code reads from its config directory.
const loginName = ".credentials.json"

// LoginMirror keeps a copy of a login file in a directory that only the
// service owns, so a sandbox can mount that directory.
//
// A container that mounts the host file itself keeps the inode it started
// with, and the tool that renews the login replaces the file with a new
// one. A directory mount shows the new file, so the copy is written by
// temp file and rename inside the mounted directory.
type LoginMirror struct {
	src, dir string
	log      *slog.Logger

	mu   sync.Mutex
	last [sha256.Size]byte
}

// NewLoginMirror creates dir (mode 0700) and copies src into it. It fails
// when src cannot be read, so a missing login shows at startup.
func NewLoginMirror(src, dir string, log *slog.Logger) (*LoginMirror, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create login mirror dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create login mirror dir: %w", err)
	}
	m := &LoginMirror{src: src, dir: dir, log: log}
	if err := m.Refresh(); err != nil {
		return nil, err
	}
	return m, nil
}

// Dir is the directory to mount, read-only, in a container.
func (m *LoginMirror) Dir() string { return m.dir }

// Path is the copy of the login file.
func (m *LoginMirror) Path() string { return filepath.Join(m.dir, loginName) }

// Refresh copies the source when its content changed. The content is never
// logged. A source that is not valid JSON is not copied, so a half-written
// file does not replace a good login.
func (m *LoginMirror) Refresh() error {
	b, err := os.ReadFile(m.src)
	if err != nil {
		return fmt.Errorf("read claude login: %w", err)
	}
	if len(bytes.TrimSpace(b)) == 0 || !json.Valid(b) {
		return fmt.Errorf("read claude login: %s is not a JSON file", filepath.Base(m.src))
	}
	sum := sha256.Sum256(b)
	m.mu.Lock()
	defer m.mu.Unlock()
	if sum == m.last {
		if _, err := os.Lstat(m.Path()); err == nil {
			return nil
		}
	}
	tmp, err := os.CreateTemp(m.dir, ".tmp-")
	if err != nil {
		return fmt.Errorf("write claude login copy: %w", err)
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if err := firstErr(werr, cerr, os.Chmod(tmp.Name(), 0o600), os.Rename(tmp.Name(), m.Path())); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write claude login copy: %w", err)
	}
	m.last = sum
	return nil
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// Watch refreshes the copy every interval until ctx ends. A failure is
// logged and the old copy stays.
func (m *LoginMirror) Watch(ctx context.Context, interval time.Duration) {
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := m.Refresh(); err != nil && m.log != nil {
					m.log.Warn("claude login copy not refreshed", "err", err)
				}
			}
		}
	}()
}
