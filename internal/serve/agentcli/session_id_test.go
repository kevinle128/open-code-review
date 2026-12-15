//go:build !windows

// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package agentcli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func writeOutput(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdout")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClaudeOutputSessionID(t *testing.T) {
	cases := []struct{ name, body, text, id string }{
		{"with id", `{"type":"result","subtype":"success","is_error":false,"result":"{}","session_id":"3f0c1c1e-8d6a-4c52-9d1c-0a7f4d6c9e11","total_cost_usd":0.1}`, "{}", "3f0c1c1e-8d6a-4c52-9d1c-0a7f4d6c9e11"},
		{"without id", `{"type":"result","subtype":"success","is_error":false,"result":"{}"}`, "{}", ""},
		{"empty id", `{"type":"result","subtype":"success","result":"{}","session_id":""}`, "{}", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, id, err := claudeOutput(writeOutput(t, tc.body))
			if err != nil || text != tc.text || id != tc.id {
				t.Fatalf("got %q %q %v", text, id, err)
			}
		})
	}
	// An error result is still an error, and the id does not hide it.
	_, _, err := claudeOutput(writeOutput(t, `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"boom","session_id":"abc"}`))
	if err == nil {
		t.Fatal("an error result was accepted")
	}
}

func TestAgyOutputConversationID(t *testing.T) {
	cases := []struct{ name, body, text, id string }{
		{"with id", `{"status":"SUCCESS","response":"hello","conversation_id":"c7d5a1e0-2b43-4f6e-8a90-5e1f0b7a3d22"}`, "hello", "c7d5a1e0-2b43-4f6e-8a90-5e1f0b7a3d22"},
		{"structured output with id", `{"status":"SUCCESS","structured_output":{"a":1},"conversation_id":"conv-1"}`, `{"a":1}`, "conv-1"},
		{"without id", `{"status":"SUCCESS","response":"hello"}`, "hello", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, id, err := agyOutput(writeOutput(t, tc.body))
			if err != nil || text != tc.text || id != tc.id {
				t.Fatalf("got %q %q %v", text, id, err)
			}
		})
	}
	if _, _, err := agyOutput(writeOutput(t, `{"status":"ERROR","response":"x","conversation_id":"c"}`)); err == nil {
		t.Fatal("a failed run was accepted")
	}
}

func TestCodexStreamThreadID(t *testing.T) {
	cases := []struct{ name, stream, msg, thread string }{
		{"with thread", `{"type":"thread.started","thread_id":"0199a213-81c0-7800-8aa1-bbab2a035a53"}
{"type":"turn.started"}
{"type":"item.completed","item":{"type":"agent_message","text":"done"}}
`, "done", "0199a213-81c0-7800-8aa1-bbab2a035a53"},
		{"without thread", `{"type":"turn.started"}
{"type":"item.completed","item":{"type":"agent_message","text":"done"}}
`, "done", ""},
		{"thread id on another event is ignored", `{"type":"turn.started","thread_id":"nope"}
{"type":"thread.started","thread_id":"real"}
`, "", "real"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, _, thread, err := codexStream(writeOutput(t, tc.stream))
			if err != nil || msg != tc.msg || thread != tc.thread {
				t.Fatalf("got %q %q %v", msg, thread, err)
			}
		})
	}
}

// TestExecReportsTheSessionOfTheRun runs each CLI against a fake binary and
// checks the id that reaches the OnSession callback.
func TestExecReportsTheSessionOfTheRun(t *testing.T) {
	claudeBody := func(withID bool) string {
		m := map[string]any{"type": "result", "subtype": "success", "result": "{}"}
		if withID {
			m["session_id"] = "claude-session-1"
		}
		b, _ := json.Marshal(m)
		return "echo '" + string(b) + "'\n"
	}
	runs := map[string]struct {
		run  func(f fixture, withID bool) (string, error)
		want string
	}{
		"codex": {func(f fixture, withID bool) (string, error) {
			stream := ""
			if withID {
				stream = `echo '{"type":"thread.started","thread_id":"codex-thread-1"}'` + "\n"
			}
			bin := writeScript(t, t.TempDir(), "codex", recorder(f.rec)+codexOut+stream+`printf '{}' > "$out"`+"\n")
			return call(f, func(inv Invocation) (string, error) {
				return Codex{Bin: bin, AuthFile: filepath.Join(t.TempDir(), "auth.json")}.Exec(context.Background(), inv)
			})
		}, "codex-thread-1"},
		"claude": {func(f fixture, withID bool) (string, error) {
			bin := writeScript(t, t.TempDir(), "claude", recorder(f.rec)+claudeBody(withID))
			return call(f, func(inv Invocation) (string, error) {
				return Claude{Bin: bin, SettingsFile: writeSettings(t, `{}`)}.Exec(context.Background(), inv)
			})
		}, "claude-session-1"},
		"agy": {func(f fixture, withID bool) (string, error) {
			body := `echo '{"status":"SUCCESS","response":"{}"}'` + "\n"
			if withID {
				body = `echo '{"status":"SUCCESS","response":"{}","conversation_id":"agy-conversation-1"}'` + "\n"
			}
			return call(f, func(inv Invocation) (string, error) {
				return Agy{Bin: fakeAgy(t, t.TempDir(), f.rec, body), TokenFile: agyToken(t)}.Exec(context.Background(), inv)
			})
		}, "agy-conversation-1"},
	}
	for name, tc := range runs {
		t.Run(name, func(t *testing.T) {
			got, err := tc.run(newFixture(t), true)
			if err != nil || got != tc.want {
				t.Fatalf("with id: %q %v", got, err)
			}
			got, err = tc.run(newFixture(t), false)
			if err != nil || got != "" {
				t.Fatalf("without id: %q %v", got, err)
			}
		})
	}
}

// call runs exec with an OnSession callback and returns the id it got. A
// callback that never fires is a failure.
func call(f fixture, exec func(Invocation) (string, error)) (string, error) {
	inv := f.inv("p")
	var got []string
	inv.OnSession = func(id string) { got = append(got, id) }
	if _, err := exec(inv); err != nil {
		return "", err
	}
	if len(got) != 1 {
		return "", &claudeError{msg: "OnSession was called a wrong number of times"}
	}
	return got[0], nil
}

func TestExecWithoutACallbackStillWorks(t *testing.T) {
	f := newFixture(t)
	bin := writeScript(t, t.TempDir(), "claude", recorder(f.rec)+`echo '{"type":"result","subtype":"success","result":"{}","session_id":"x"}'`+"\n")
	if _, err := (Claude{Bin: bin, SettingsFile: writeSettings(t, `{}`)}).Exec(context.Background(), f.inv("p")); err != nil {
		t.Fatal(err)
	}
}
