// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package events

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func do(t *testing.T, h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const goodBody = `{"url":"https://plane.test/hook","secret":"0123456789abcdef","kinds":["chain.finished","review.started"]}`

func TestAdminAuth(t *testing.T) {
	svc, _ := newService(t, t.TempDir())
	h := svc.AdminHandler("admin-token")
	for _, tc := range []struct{ token string }{{""}, {"wrong"}} {
		if rec := do(t, h, "GET", "/api/admin/check", tc.token, ""); rec.Code != 401 {
			t.Fatalf("token %q: %d", tc.token, rec.Code)
		}
		if rec := do(t, h, "PUT", "/api/subscriptions/x", tc.token, goodBody); rec.Code != 401 {
			t.Fatalf("token %q put: %d", tc.token, rec.Code)
		}
	}
	rec := do(t, h, "GET", "/api/admin/check", "admin-token", "")
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"status":"ok"}` {
		t.Fatalf("check %d %s", rec.Code, rec.Body)
	}
	closed := svc.AdminHandler("")
	if rec := do(t, closed, "GET", "/api/admin/check", "anything", ""); rec.Code != 503 {
		t.Fatalf("empty token: %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/api/other", "admin-token", ""); rec.Code != 404 {
		t.Fatalf("other path: %d", rec.Code)
	}
}

func TestAdminSubscriptionLifecycle(t *testing.T) {
	dir := t.TempDir()
	svc, _ := newService(t, dir)
	h := svc.AdminHandler("t")
	rec := do(t, h, "PUT", "/api/subscriptions/plane:vtc:game", "t", goodBody)
	if rec.Code != 200 {
		t.Fatalf("put %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "0123456789abcdef") {
		t.Fatal("secret in response")
	}
	var sub map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &sub); err != nil || sub["consumer"] != "plane:vtc:game" || sub["url"] != "https://plane.test/hook" {
		t.Fatalf("put body %s", rec.Body)
	}
	rec = do(t, h, "PUT", "/api/subscriptions/plane:vtc:game", "t", strings.Replace(goodBody, "plane.test/hook", "plane.test/other", 1))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "plane.test/other") {
		t.Fatalf("update %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, "GET", "/api/subscriptions/plane:vtc:game", "t", "")
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "secret") || !strings.Contains(rec.Body.String(), "chain.finished") {
		t.Fatalf("get %d %s", rec.Code, rec.Body)
	}
	if rec = do(t, h, "GET", "/api/subscriptions/unknown", "t", ""); rec.Code != 404 {
		t.Fatalf("get unknown %d", rec.Code)
	}
	st, err := os.Stat(filepath.Join(dir, "subscriptions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	for i := 0; i < 2; i++ {
		if rec = do(t, h, "DELETE", "/api/subscriptions/plane:vtc:game", "t", ""); rec.Code != 204 {
			t.Fatalf("delete %d: %d", i, rec.Code)
		}
	}
	if rec = do(t, h, "GET", "/api/subscriptions/plane:vtc:game", "t", ""); rec.Code != 404 {
		t.Fatalf("get after delete %d", rec.Code)
	}
}

func TestAdminRejectsBadInput(t *testing.T) {
	svc, _ := newService(t, t.TempDir())
	h := svc.AdminHandler("t")
	cases := map[string]struct{ path, body string }{
		"bad consumer": {"/api/subscriptions/a%2Fb", goodBody},
		"not json":     {"/api/subscriptions/x", "{"},
		"bad url":      {"/api/subscriptions/x", `{"url":"nope","secret":"0123456789abcdef","kinds":["chain.finished"]}`},
		"bad kinds":    {"/api/subscriptions/x", `{"url":"https://h/x","secret":"0123456789abcdef","kinds":[]}`},
		"bad secret":   {"/api/subscriptions/x", `{"url":"https://h/x","secret":"x","kinds":["chain.finished"]}`},
		"unknown key":  {"/api/subscriptions/x", `{"url":"https://h/x","secret":"0123456789abcdef","kinds":["chain.finished"],"extra":1}`},
	}
	for name, c := range cases {
		if rec := do(t, h, "PUT", c.path, "t", c.body); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := do(t, h, "DELETE", "/api/subscriptions/a%2Fb", "t", ""); rec.Code != 400 {
		t.Errorf("delete bad consumer: %d", rec.Code)
	}
}
