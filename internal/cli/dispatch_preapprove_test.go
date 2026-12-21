package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const preToolUseInput = `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"git push origin main"}}`

// wantAllowOutput is the exact bytes claude reads, pinned as a string so a
// key rename or wrapper change cannot pass unnoticed.
const wantAllowOutput = `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","permissionDecisionReason":"Approved in Leo Chat"}}` + "\n"

func runPreapprove(t *testing.T, payload string) (stdout string, err error) {
	t.Helper()
	cmd := newDispatchPreapproveCmd()
	var out bytes.Buffer
	cmd.SetIn(strings.NewReader(payload))
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(nil)
	err = cmd.Execute()
	return out.String(), err
}

func preapproveEnv(t *testing.T, port string) {
	t.Helper()
	clearReportEnv(t)
	t.Setenv("LEO_ATTENTION_TOKEN", "launch-tok")
	t.Setenv("LEO_WEB_PORT", port)
	t.Setenv("LEO_API_TOKEN", "agent-token")
}

func TestPreapprove_PrintsAllowOnGrant(t *testing.T) {
	port, got := agentPermissionDaemon(t, `{"ok":true,"data":{"allow":true}}`)
	preapproveEnv(t, port)

	out, err := runPreapprove(t, preToolUseInput)
	if err != nil {
		t.Fatal(err)
	}
	if out != wantAllowOutput {
		t.Fatalf("stdout =\n%s\nwant\n%s", out, wantAllowOutput)
	}
	if got.path != "/api/agent/preapprove" || got.auth != "Bearer agent-token" {
		t.Fatalf("request = %+v", *got)
	}
	var sent struct {
		Token   string          `json:"token"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(got.body, &sent); err != nil || sent.Token != "launch-tok" || string(sent.Payload) != preToolUseInput {
		t.Fatalf("body = %s", got.body)
	}
}

func TestPreapprove_SilentOnDeny_500_BadJSON_Unreachable_Timeout(t *testing.T) {
	replies := map[string]string{
		"no grant":            `{"ok":true,"data":{"allow":false}}`,
		"empty data":          `{"ok":true,"data":{}}`,
		"not ok":              `{"ok":false,"data":{"allow":true}}`,
		"allow as a string":   `{"ok":true,"data":{"allow":"true"}}`,
		"allow as a number":   `{"ok":true,"data":{"allow":1}}`,
		"trailing data":       `{"ok":true,"data":{"allow":true}} {"x":1}`,
		"not json":            `allow`,
		"empty body":          ``,
		"truncated":           `{"ok":true,"data":{"allow":tr`,
		"allow outside data":  `{"ok":true,"allow":true}`,
		"data is a bare bool": `{"ok":true,"data":true}`,
	}
	for name, reply := range replies {
		t.Run(name, func(t *testing.T) {
			port, _ := agentPermissionDaemon(t, reply)
			preapproveEnv(t, port)
			if out, err := runPreapprove(t, preToolUseInput); err != nil || out != "" {
				t.Fatalf("stdout %q, err %v; want silence", out, err)
			}
		})
	}

	t.Run("status 500", func(t *testing.T) {
		port := statusDaemon(t, http.StatusInternalServerError, `{"ok":true,"data":{"allow":true}}`)
		preapproveEnv(t, port)
		if out, err := runPreapprove(t, preToolUseInput); err != nil || out != "" {
			t.Fatalf("stdout %q, err %v; want silence", out, err)
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
		_ = l.Close() // nothing listens any more
		preapproveEnv(t, port)
		if out, err := runPreapprove(t, preToolUseInput); err != nil || out != "" {
			t.Fatalf("stdout %q, err %v; want silence", out, err)
		}
	})

	t.Run("daemon never answers", func(t *testing.T) {
		release := make(chan struct{})
		var asked atomic.Int32
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			asked.Add(1)
			<-release
		})}
		go func() { _ = srv.Serve(l) }()
		t.Cleanup(func() { close(release); _ = srv.Close() })
		prev := preapproveTimeout
		preapproveTimeout = 50 * time.Millisecond
		t.Cleanup(func() { preapproveTimeout = prev })
		preapproveEnv(t, strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
		if out, err := runPreapprove(t, preToolUseInput); err != nil || out != "" {
			t.Fatalf("stdout %q, err %v; want silence", out, err)
		}
		if asked.Load() != 1 {
			t.Fatalf("daemon asked %d times, want one attempt (no retries)", asked.Load())
		}
	})

	t.Run("stdin never closes", func(t *testing.T) {
		port, got := agentPermissionDaemon(t, `{"ok":true,"data":{"allow":true}}`)
		preapproveEnv(t, port)
		prev := preapproveTimeout
		preapproveTimeout = 50 * time.Millisecond
		t.Cleanup(func() { preapproveTimeout = prev })
		pr, pw := io.Pipe()
		t.Cleanup(func() { _ = pw.Close() })
		cmd := newDispatchPreapproveCmd()
		var out bytes.Buffer
		cmd.SetIn(pr)
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(nil)
		if err := cmd.Execute(); err != nil || out.Len() != 0 || got.path != "" {
			t.Fatalf("stdout %q, err %v, request %+v; want silence and no request", out.String(), err, *got)
		}
	})
}

func statusDaemon(t *testing.T, status int, body string) (port string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

func TestPreapprove_SilentInDispatch(t *testing.T) {
	port, got := agentPermissionDaemon(t, `{"ok":true,"data":{"allow":true}}`)
	preapproveEnv(t, port)
	t.Setenv("LEO_DISPATCH_ID", "d-test")
	if out, err := runPreapprove(t, preToolUseInput); err != nil || out != "" || got.path != "" {
		t.Fatalf("stdout %q, err %v, request %+v; a dispatch must never be allowed or even ask", out, err, *got)
	}
}

func TestPreapprove_SilentOutsideLeo(t *testing.T) {
	port, got := agentPermissionDaemon(t, `{"ok":true,"data":{"allow":true}}`)
	for name, set := range map[string]func(){
		"no token": func() { t.Setenv("LEO_WEB_PORT", port) },
		"no port":  func() { t.Setenv("LEO_ATTENTION_TOKEN", "launch-tok") },
		"bad port": func() { t.Setenv("LEO_ATTENTION_TOKEN", "launch-tok"); t.Setenv("LEO_WEB_PORT", "http://evil") },
	} {
		t.Run(name, func(t *testing.T) {
			clearReportEnv(t)
			set()
			if out, err := runPreapprove(t, preToolUseInput); err != nil || out != "" || got.path != "" {
				t.Fatalf("stdout %q, err %v, request %+v", out, err, *got)
			}
		})
	}
}
