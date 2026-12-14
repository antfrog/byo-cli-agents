package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

func TestResumeACPConversation(t *testing.T) {
	replies := strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"result":{}}
{"jsonrpc":"2.0","id":3,"result":{}}
{"jsonrpc":"2.0","id":"permission","method":"session/request_permission","params":{}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"other","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ignore"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"conversation","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"remembered"}}}}
{"jsonrpc":"2.0","id":4,"result":{"stopReason":"end_turn"}}
`)
	var writes bytes.Buffer
	client := acpClient{input: json.NewEncoder(&writes), output: bufio.NewScanner(replies)}
	reply, err := promptACP(&client, "/tmp/workspace", turn{SessionID: "conversation", Prompt: "repeat"})
	if err != nil || reply != (answer{SessionID: "conversation", Text: "remembered"}) {
		t.Fatalf("unexpected reply: %v, %v", reply, err)
	}
	calls := bufio.NewScanner(&writes)
	for _, method := range []string{"initialize", "session/resume", "session/set_mode", "session/prompt"} {
		var message acpMessage
		if !calls.Scan() || json.Unmarshal(calls.Bytes(), &message) != nil || message.Method != method {
			t.Fatalf("expected ACP method %s", method)
		}
	}
	var denied acpMessage
	if !calls.Scan() || json.Unmarshal(calls.Bytes(), &denied) != nil ||
		string(denied.ID) != `"permission"` || !bytes.Contains(denied.Result, []byte(`"cancelled"`)) {
		t.Fatal("ACP permission request was not declined")
	}
}

func TestResumeFailureFallsBackToNewSession(t *testing.T) {
	for _, tc := range []struct {
		name  string
		error string
	}{
		{name: "resource not found", error: `{"code":-32002,"message":"Session not found: expired"}`},
		{name: "session expired", error: `{"code":-32000,"message":"session expired"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"error":` + tc.error + `}
{"jsonrpc":"2.0","id":3,"result":{"sessionId":"fresh"}}
{"jsonrpc":"2.0","id":4,"result":{}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"fresh","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"recovered"}}}}
{"jsonrpc":"2.0","id":5,"result":{"stopReason":"end_turn"}}
`)
			var writes bytes.Buffer
			client := acpClient{input: json.NewEncoder(&writes), output: bufio.NewScanner(replies)}
			reply, err := promptACP(&client, "/tmp/workspace", turn{SessionID: "expired", Prompt: "hello"})
			if err != nil || reply != (answer{SessionID: "fresh", Text: "recovered"}) {
				t.Fatalf("unexpected reply: %v, %v", reply, err)
			}
			calls := bufio.NewScanner(&writes)
			for _, method := range []string{"initialize", "session/resume", "session/new", "session/set_mode", "session/prompt"} {
				var message acpMessage
				if !calls.Scan() || json.Unmarshal(calls.Bytes(), &message) != nil || message.Method != method {
					t.Fatalf("expected ACP method %s", method)
				}
				if method == "session/new" && bytes.Contains(message.Params, []byte("sessionId")) {
					t.Fatalf("session/new should not include sessionId: %s", message.Params)
				}
				if (method == "session/set_mode" || method == "session/prompt") && !bytes.Contains(message.Params, []byte(`"sessionId":"fresh"`)) {
					t.Fatalf("%s did not use new session ID: %s", method, message.Params)
				}
			}
		})
	}
}

func TestResumeInternalErrorDoesNotFallback(t *testing.T) {
	replies := strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"internal error"}}
`)
	var writes bytes.Buffer
	client := acpClient{input: json.NewEncoder(&writes), output: bufio.NewScanner(replies)}
	_, err := promptACP(&client, "/tmp/workspace", turn{SessionID: "existing", Prompt: "hello"})
	if err == nil {
		t.Fatal("expected error on internal resume failure")
	}
	calls := bufio.NewScanner(&writes)
	for _, method := range []string{"initialize", "session/resume"} {
		var message acpMessage
		if !calls.Scan() || json.Unmarshal(calls.Bytes(), &message) != nil || message.Method != method {
			t.Fatalf("expected ACP method %s", method)
		}
	}
	if calls.Scan() {
		t.Fatalf("unexpected extra ACP call: %s", calls.Text())
	}
}

func TestResumeReadFailureUsesSessionLoad(t *testing.T) {
	t.Run("not found falls back to new", func(t *testing.T) {
		replies := strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"Failed to read session expired; retry, or load it with session/load"}}
{"jsonrpc":"2.0","id":3,"error":{"code":-32002,"message":"Session not found: expired"}}
{"jsonrpc":"2.0","id":4,"result":{"sessionId":"fresh"}}
{"jsonrpc":"2.0","id":5,"result":{}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"fresh","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"recovered"}}}}
{"jsonrpc":"2.0","id":6,"result":{"stopReason":"end_turn"}}
`)
		var writes bytes.Buffer
		client := acpClient{input: json.NewEncoder(&writes), output: bufio.NewScanner(replies)}
		reply, err := promptACP(&client, "/tmp/workspace", turn{SessionID: "expired", Prompt: "hello"})
		if err != nil || reply != (answer{SessionID: "fresh", Text: "recovered"}) {
			t.Fatalf("unexpected reply: %v, %v", reply, err)
		}
		calls := bufio.NewScanner(&writes)
		for _, method := range []string{"initialize", "session/resume", "session/load", "session/new", "session/set_mode", "session/prompt"} {
			var message acpMessage
			if !calls.Scan() || json.Unmarshal(calls.Bytes(), &message) != nil || message.Method != method {
				t.Fatalf("expected ACP method %s", method)
			}
		}
	})

	t.Run("loaded preserves existing session", func(t *testing.T) {
		replies := strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"Failed to read session existing; retry, or load it with session/load"}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"existing","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"history"}}}}
{"jsonrpc":"2.0","id":3,"result":{}}
{"jsonrpc":"2.0","id":4,"result":{}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"existing","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"continued"}}}}
{"jsonrpc":"2.0","id":5,"result":{"stopReason":"end_turn"}}
`)
		var writes bytes.Buffer
		client := acpClient{input: json.NewEncoder(&writes), output: bufio.NewScanner(replies)}
		reply, err := promptACP(&client, "/tmp/workspace", turn{SessionID: "existing", Prompt: "hello"})
		if err != nil || reply != (answer{SessionID: "existing", Text: "continued"}) {
			t.Fatalf("unexpected reply: %v, %v", reply, err)
		}
		calls := bufio.NewScanner(&writes)
		for _, method := range []string{"initialize", "session/resume", "session/load", "session/set_mode", "session/prompt"} {
			var message acpMessage
			if !calls.Scan() || json.Unmarshal(calls.Bytes(), &message) != nil || message.Method != method {
				t.Fatalf("expected ACP method %s", method)
			}
		}
	})

	t.Run("load internal error does not fallback", func(t *testing.T) {
		replies := strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"Failed to read session existing; retry, or load it with session/load"}}
{"jsonrpc":"2.0","id":3,"error":{"code":-32603,"message":"internal error"}}
`)
		var writes bytes.Buffer
		client := acpClient{input: json.NewEncoder(&writes), output: bufio.NewScanner(replies)}
		_, err := promptACP(&client, "/tmp/workspace", turn{SessionID: "existing", Prompt: "hello"})
		if err == nil {
			t.Fatal("expected error when session/load fails internally")
		}
		calls := bufio.NewScanner(&writes)
		for _, method := range []string{"initialize", "session/resume", "session/load"} {
			var message acpMessage
			if !calls.Scan() || json.Unmarshal(calls.Bytes(), &message) != nil || message.Method != method {
				t.Fatalf("expected ACP method %s", method)
			}
		}
		if calls.Scan() {
			t.Fatalf("unexpected extra ACP call: %s", calls.Text())
		}
	})
}

func TestResumeLoginRequiredDoesNotFallback(t *testing.T) {
	replies := strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}
{"jsonrpc":"2.0","id":2,"error":{"code":-32000,"message":"Authentication required"}}
`)
	var writes bytes.Buffer
	client := acpClient{input: json.NewEncoder(&writes), output: bufio.NewScanner(replies)}
	_, err := promptACP(&client, "/tmp/workspace", turn{SessionID: "expired", Prompt: "hello"})
	if !errors.Is(err, errLoginRequired) {
		t.Fatalf("expected errLoginRequired, got %v", err)
	}
	calls := bufio.NewScanner(&writes)
	for _, method := range []string{"initialize", "session/resume"} {
		var message acpMessage
		if !calls.Scan() || json.Unmarshal(calls.Bytes(), &message) != nil || message.Method != method {
			t.Fatalf("expected ACP method %s", method)
		}
	}
	if calls.Scan() {
		t.Fatalf("unexpected extra ACP call: %s", calls.Text())
	}
}

func TestRunnerRequiresGatewayCredential(t *testing.T) {
	calls := 0
	handler := runnerHandler("expected", func(_ context.Context, input turn) (answer, error) {
		calls++
		return answer{SessionID: input.SessionID, Text: input.Prompt}, nil
	})
	for _, request := range []struct {
		token  string
		status int
	}{{"placeholder", http.StatusForbidden}, {"expected", http.StatusOK}} {
		req := httptest.NewRequest(http.MethodPost, "/v1/turn",
			strings.NewReader(`{"contextId":"test","sessionId":"session","prompt":"hello"}`))
		req.Header.Set("Authorization", "Bearer "+request.token)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code != request.status {
			t.Fatalf("status %d, expected %d", recorder.Code, request.status)
		}
	}
	if calls != 1 {
		t.Fatalf("forwarded %d requests, expected one", calls)
	}
}

func TestActorForwardsTemplateInstructions(t *testing.T) {
	for _, tc := range []struct {
		name         string
		instructions string
		message      string
		want         string
	}{
		{name: "plain", message: "an event", want: "an event"},
		{
			name: "configured", instructions: "Diagnose the outage.", message: "an event",
			want: "Agent instructions:\nDiagnose the outage.\n\nUser message:\nan event",
		},
		{name: "blank message", instructions: "Diagnose the outage.", message: " "},
		{name: "combined limit", instructions: "Diagnose the outage.", message: strings.Repeat("x", maxPromptBytes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var input turn
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if tc.want == "" || input.Prompt != tc.want {
					t.Errorf("unexpected forwarded prompt (%d bytes)", len(input.Prompt))
				}
				_ = json.NewEncoder(w).Encode(answer{SessionID: "session", Text: "response"})
			}))
			defer server.Close()

			executor := actorExecutor{
				endpoint: server.URL, client: server.Client(), stateDir: t.TempDir(), instructions: tc.instructions,
			}
			request := &a2asrv.ExecutorContext{
				ContextID: "context", Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(tc.message)),
			}
			got, err := executor.prompt(context.Background(), request)
			if tc.want == "" {
				if err == nil {
					t.Fatal("expected invalid message to be rejected")
				}
				return
			}
			if err != nil || got != "response" {
				t.Fatalf("answer = %q, error = %v", got, err)
			}
		})
	}

	t.Run("only prepended on first turn per context", func(t *testing.T) {
		var seen []turn
		failNext := true
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var input turn
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			seen = append(seen, input)
			if failNext {
				failNext = false
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			sessionID := input.SessionID
			if sessionID == "" {
				sessionID = "sess-" + input.ContextID
			}
			_ = json.NewEncoder(w).Encode(answer{SessionID: sessionID, Text: "ok"})
		}))
		defer server.Close()

		executor := &actorExecutor{
			endpoint:     server.URL,
			client:       server.Client(),
			stateDir:     t.TempDir(),
			instructions: "Diagnose the outage.",
		}
		send := func(contextID, msg string) error {
			req := &a2asrv.ExecutorContext{
				ContextID: contextID,
				Message:   a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(msg)),
			}
			_, err := executor.prompt(context.Background(), req)
			return err
		}

		// Failed first turn does not store a session, so retry still prepends instructions.
		if err := send("ctx-a", "first"); err == nil {
			t.Fatal("expected first attempt to fail")
		}
		if err := send("ctx-a", "first retry"); err != nil {
			t.Fatalf("retry error = %v", err)
		}
		// Resumed turns omit instructions and get the full 16 KiB budget.
		if err := send("ctx-a", "second"); err != nil {
			t.Fatalf("second turn error = %v", err)
		}
		fullBudget := strings.Repeat("y", maxPromptBytes)
		if err := send("ctx-a", fullBudget); err != nil {
			t.Fatalf("full-budget resumed turn error = %v", err)
		}
		// A separate context still gets instructions on its own first turn.
		if err := send("ctx-b", "hello b"); err != nil {
			t.Fatalf("ctx-b first turn error = %v", err)
		}

		want := []string{
			"Agent instructions:\nDiagnose the outage.\n\nUser message:\nfirst",
			"Agent instructions:\nDiagnose the outage.\n\nUser message:\nfirst retry",
			"second",
			fullBudget,
			"Agent instructions:\nDiagnose the outage.\n\nUser message:\nhello b",
		}
		if len(seen) != len(want) {
			t.Fatalf("got %d turns, want %d", len(seen), len(want))
		}
		for i, w := range want {
			if seen[i].Prompt != w {
				t.Fatalf("turn %d prompt mismatch: got %d bytes, want %d bytes", i, len(seen[i].Prompt), len(w))
			}
		}
	})
}

func TestActorIsolatesSessionsPerContext(t *testing.T) {
	var seen []turn
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input turn
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		seen = append(seen, input)
		sessionID := input.SessionID
		if sessionID == "" {
			sessionID = "sess-" + input.ContextID
		}
		_ = json.NewEncoder(w).Encode(answer{SessionID: sessionID, Text: "ok-" + sessionID})
	}))
	defer server.Close()

	stateDir := t.TempDir()
	executor := actorExecutor{endpoint: server.URL, client: server.Client(), stateDir: stateDir}

	call := func(contextID, msg string) string {
		t.Helper()
		req := &a2asrv.ExecutorContext{
			ContextID: contextID,
			Message:   a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(msg)),
		}
		got, err := executor.prompt(context.Background(), req)
		if err != nil {
			t.Fatalf("prompt(%q) error = %v", contextID, err)
		}
		return got
	}

	call("ctx-a", "first a")
	call("ctx-b", "first b")
	call("ctx-a", "second a")
	call("ctx-b", "second b")

	wantSessions := []string{"", "", "sess-ctx-a", "sess-ctx-b"}
	if len(seen) != len(wantSessions) {
		t.Fatalf("got %d turns, want %d", len(seen), len(wantSessions))
	}
	for i, want := range wantSessions {
		if seen[i].SessionID != want {
			t.Fatalf("turn %d (context %q): SessionID = %q, want %q", i, seen[i].ContextID, seen[i].SessionID, want)
		}
	}
	for _, ctxID := range []string{"ctx-a", "ctx-b"} {
		data, err := os.ReadFile(filepath.Join(stateDir, "sessions", contextHash(ctxID)))
		if err != nil || string(data) != "sess-"+ctxID {
			t.Fatalf("stored session for %q = %q, err = %v", ctxID, string(data), err)
		}
	}
}

func TestActorOverwritesReplacedSessionID(t *testing.T) {
	var seen []string
	replies := []string{"session-1", "session-2", "session-2"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input turn
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		idx := len(seen)
		seen = append(seen, input.SessionID)
		_ = json.NewEncoder(w).Encode(answer{SessionID: replies[idx], Text: "ok"})
	}))
	defer server.Close()

	stateDir := t.TempDir()
	executor := actorExecutor{endpoint: server.URL, client: server.Client(), stateDir: stateDir}
	req := &a2asrv.ExecutorContext{
		ContextID: "ctx-1",
		Message:   a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello")),
	}
	for range 3 {
		if _, err := executor.prompt(context.Background(), req); err != nil {
			t.Fatalf("prompt error = %v", err)
		}
	}

	want := []string{"", "session-1", "session-2"}
	for i, w := range want {
		if seen[i] != w {
			t.Fatalf("turn %d: sent SessionID = %q, want %q", i, seen[i], w)
		}
	}
	stored, err := os.ReadFile(filepath.Join(stateDir, "sessions", contextHash("ctx-1")))
	if err != nil || string(stored) != "session-2" {
		t.Fatalf("stored session = %q, err = %v", string(stored), err)
	}
}

func TestActorSerializesTurnsPerContext(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	turn1Entered := make(chan struct{})
	releaseTurn1 := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input turn
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		callIndex := len(seen)
		seen = append(seen, input.SessionID)
		mu.Unlock()

		sessionID := input.SessionID
		if sessionID == "" {
			sessionID = "session-1"
		}
		if callIndex == 0 {
			close(turn1Entered)
			<-releaseTurn1
		}
		_ = json.NewEncoder(w).Encode(answer{SessionID: sessionID, Text: "ok"})
	}))
	defer server.Close()

	stateDir := t.TempDir()
	executor := &actorExecutor{endpoint: server.URL, client: server.Client(), stateDir: stateDir}
	newReq := func(msg string) *a2asrv.ExecutorContext {
		return &a2asrv.ExecutorContext{
			ContextID: "ctx-1",
			Message:   a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(msg)),
		}
	}

	errCh := make(chan error, 2)
	go func() {
		_, err := executor.prompt(context.Background(), newReq("turn 1"))
		errCh <- err
	}()
	<-turn1Entered

	go func() {
		_, err := executor.prompt(context.Background(), newReq("turn 2"))
		errCh <- err
	}()

	key := contextHash("ctx-1")
	deadline := time.Now().Add(2 * time.Second)
	for {
		executor.locks.mu.Lock()
		entry := executor.locks.locks[key]
		refs := 0
		if entry != nil {
			refs = entry.refs
		}
		executor.locks.mu.Unlock()
		if refs == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for second turn to queue on context lock")
		}
		time.Sleep(time.Millisecond)
	}

	// Verify canceled context does not hang behind the held lock.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := executor.prompt(canceledCtx, newReq("canceled")); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	mu.Lock()
	if len(seen) != 1 {
		mu.Unlock()
		t.Fatalf("expected only first turn to reach runner while in flight, got %d", len(seen))
	}
	mu.Unlock()

	close(releaseTurn1)
	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("prompt error = %v", err)
		}
	}

	if _, err := executor.prompt(context.Background(), newReq("turn 3")); err != nil {
		t.Fatalf("turn 3 error = %v", err)
	}

	want := []string{"", "session-1", "session-1"}
	if len(seen) != len(want) {
		t.Fatalf("got %d turns, want %d", len(seen), len(want))
	}
	for i, w := range want {
		if seen[i] != w {
			t.Fatalf("turn %d: sent SessionID = %q, want %q", i, seen[i], w)
		}
	}

	executor.locks.mu.Lock()
	remaining := len(executor.locks.locks)
	executor.locks.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected all context locks cleaned up, %d remaining", remaining)
	}
}

func TestRunnerEndpointNormalization(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: "", wantErr: true},
		{raw: "   ", wantErr: true},
		{raw: "/", wantErr: true},
		{raw: "///", wantErr: true},
		{raw: " / ", wantErr: true},
		{raw: "http://agy-runner:8080", want: "http://agy-runner:8080"},
		{raw: "http://agy-runner:8080/", want: "http://agy-runner:8080"},
		{raw: "http://agy-runner:8080///", want: "http://agy-runner:8080"},
		{raw: " http://agy-runner:8080/ ", want: "http://agy-runner:8080"},
	} {
		got, err := runnerEndpoint(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("runnerEndpoint(%q) = %q, expected error", tc.raw, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("runnerEndpoint(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}
}

func TestServeActorRejectsSlashOnlyRunnerURL(t *testing.T) {
	t.Setenv("RUNNER_URL", "///")
	if err := serveActor(); err == nil || err.Error() != "RUNNER_URL is required" {
		t.Fatalf("serveActor() error = %v, want RUNNER_URL is required", err)
	}
}

func TestActorTrimsTrailingSlashInRequestPath(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewEncoder(w).Encode(answer{SessionID: "session-1", Text: "ok"})
	}))
	defer server.Close()

	executor := &actorExecutor{
		endpoint: server.URL + "///",
		client:   server.Client(),
		stateDir: t.TempDir(),
	}
	req := &a2asrv.ExecutorContext{
		ContextID: "ctx-1",
		Message:   a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello")),
	}
	got, err := executor.prompt(context.Background(), req)
	if err != nil || got != "ok" {
		t.Fatalf("prompt() = (%q, %v), want (\"ok\", nil)", got, err)
	}
	if gotPath != "/v1/turn" {
		t.Fatalf("request path = %q, want /v1/turn", gotPath)
	}
}

func TestTailBuffer(t *testing.T) {
	t.Run("exact fit is not truncated", func(t *testing.T) {
		buf := newTailBuffer(8)
		_, _ = buf.Write([]byte("1234"))
		_, _ = buf.Write([]byte("5678"))
		got, truncated := buf.Snapshot()
		if got != "12345678" || truncated {
			t.Fatalf("Snapshot() = (%q, %v), want (\"12345678\", false)", got, truncated)
		}
	})

	t.Run("wraps and keeps tail", func(t *testing.T) {
		buf := newTailBuffer(8)
		for _, chunk := range []string{"12345", "67890", "abc"} {
			n, err := buf.Write([]byte(chunk))
			if err != nil || n != len(chunk) {
				t.Fatalf("Write(%q) = (%d, %v)", chunk, n, err)
			}
		}
		got, truncated := buf.Snapshot()
		if got != "67890abc" || !truncated {
			t.Fatalf("Snapshot() = (%q, %v), want (\"67890abc\", true)", got, truncated)
		}
	})

	t.Run("single write larger than limit", func(t *testing.T) {
		buf := newTailBuffer(8)
		n, err := buf.Write([]byte("abcdefghijkl"))
		if err != nil || n != 12 {
			t.Fatalf("Write() = (%d, %v)", n, err)
		}
		got, truncated := buf.Snapshot()
		if got != "efghijkl" || !truncated {
			t.Fatalf("Snapshot() = (%q, %v), want (\"efghijkl\", true)", got, truncated)
		}
	})

	t.Run("trims partial leading utf8 rune on truncation", func(t *testing.T) {
		buf := newTailBuffer(7)
		_, _ = buf.Write([]byte("가나다라"))
		got, truncated := buf.Snapshot()
		if !truncated || !utf8.ValidString(got) || got != "다라" {
			t.Fatalf("Snapshot() = (%q, %v), want valid UTF-8 \"다라\" and truncated=true", got, truncated)
		}
	})
}

func TestHelperACPProcess(t *testing.T) {
	mode := os.Getenv("AGY_TEST_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "crash":
		_, _ = fmt.Fprintln(os.Stderr, "fatal: credential store unavailable")
		os.Exit(1)
	case "noisy-crash":
		_, _ = fmt.Fprint(os.Stderr, "OLD_MARKER\n")
		_, _ = fmt.Fprint(os.Stderr, strings.Repeat("x", maxStderrBytes*2))
		_, _ = fmt.Fprint(os.Stderr, "\nTAIL_MARKER\n")
		os.Exit(1)
	case "success-with-stderr":
		_, _ = fmt.Fprintln(os.Stderr, "debug: noisy startup warning")
		scanner := bufio.NewScanner(os.Stdin)
		enc := json.NewEncoder(os.Stdout)
		for scanner.Scan() {
			var msg acpMessage
			if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
				os.Exit(2)
			}
			switch msg.Method {
			case "initialize":
				_ = enc.Encode(acpMessage{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{"protocolVersion":1}`)})
			case "session/new":
				_ = enc.Encode(acpMessage{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{"sessionId":"s1"}`)})
			case "session/set_mode":
				_ = enc.Encode(acpMessage{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)})
			case "session/prompt":
				_ = enc.Encode(acpMessage{
					JSONRPC: "2.0",
					Method:  "session/update",
					Params:  json.RawMessage(`{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello"}}}`),
				})
				_ = enc.Encode(acpMessage{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{"stopReason":"end_turn"}`)})
				os.Exit(0)
			}
		}
		os.Exit(0)
	}
}

func TestRunCommandTurnStderrLogging(t *testing.T) {
	helperService := func(t *testing.T, mode string, logs *[]string) *runnerService {
		t.Helper()
		return &runnerService{
			backend: &agyBackend{
				bin:  os.Args[0],
				args: []string{"-test.run=^TestHelperACPProcess$"},
				env:  append(os.Environ(), "AGY_TEST_HELPER_MODE="+mode),
			},
			workspaceRoot: t.TempDir(),
			logf: func(format string, args ...any) {
				*logs = append(*logs, fmt.Sprintf(format, args...))
			},
		}
	}

	t.Run("logs stderr on failure", func(t *testing.T) {
		var logs []string
		_, err := helperService(t, "crash", &logs).runTurn(context.Background(), turn{ContextID: "ctx-1", Prompt: "hi"})
		if err == nil {
			t.Fatal("expected error from crashing helper")
		}
		if len(logs) != 1 || !strings.Contains(logs[0], "fatal: credential store unavailable") {
			t.Fatalf("unexpected logs: %v", logs)
		}
		if strings.Contains(logs[0], "stderr (truncated):") {
			t.Fatalf("small stderr should not be marked truncated: %s", logs[0])
		}
	})

	t.Run("truncates large stderr to tail", func(t *testing.T) {
		var logs []string
		_, err := helperService(t, "noisy-crash", &logs).runTurn(context.Background(), turn{ContextID: "ctx-2", Prompt: "hi"})
		if err == nil {
			t.Fatal("expected error from noisy crashing helper")
		}
		if len(logs) != 1 {
			t.Fatalf("expected 1 log entry, got %d: %v", len(logs), logs)
		}
		if !strings.Contains(logs[0], "stderr (truncated):") || !strings.Contains(logs[0], "TAIL_MARKER") {
			t.Fatalf("expected truncated tail in log, got len=%d", len(logs[0]))
		}
		if strings.Contains(logs[0], "OLD_MARKER") {
			t.Fatal("expected old stderr bytes to be dropped")
		}
		if len(logs[0]) > maxStderrBytes+512 {
			t.Fatalf("log line too large: %d bytes", len(logs[0]))
		}
	})

	t.Run("does not log stderr on success", func(t *testing.T) {
		var logs []string
		got, err := helperService(t, "success-with-stderr", &logs).runTurn(context.Background(), turn{ContextID: "ctx-3", Prompt: "hi"})
		if err != nil || got != (answer{SessionID: "s1", Text: "hello"}) {
			t.Fatalf("runTurn() = (%v, %v)", got, err)
		}
		if len(logs) != 0 {
			t.Fatalf("expected no logs on success, got %v", logs)
		}
	})

	t.Run("http response hides stderr while runner logs it", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "crash", &logs)
		handler := runnerHandler("secret-token", svc.runTurn)
		req := httptest.NewRequest(http.MethodPost, "/v1/turn", strings.NewReader(`{"contextId":"ctx-4","prompt":"hi"}`))
		req.Header.Set("Authorization", "Bearer secret-token")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)

		if recorder.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadGateway)
		}
		if strings.Contains(recorder.Body.String(), "credential store unavailable") {
			t.Fatalf("stderr leaked in HTTP response: %q", recorder.Body.String())
		}
		if len(logs) != 1 || !strings.Contains(logs[0], "fatal: credential store unavailable") {
			t.Fatalf("expected stderr in runner logs, got %v", logs)
		}
	})
}

type stubBackend struct {
	name string
	run  func(ctx context.Context, request turn, runtime turnRuntime) (answer, error)
}

func (b stubBackend) Name() string { return b.name }

func (b stubBackend) RunTurn(ctx context.Context, request turn, runtime turnRuntime) (answer, error) {
	return b.run(ctx, request, runtime)
}

func TestLoadRunnerConfig(t *testing.T) {
	validToken := strings.Repeat("a", 32)
	mapEnv := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}

	t.Run("requires 32-byte RUNNER_TOKEN", func(t *testing.T) {
		for _, token := range []string{"", "short-token"} {
			_, err := loadRunnerConfig(mapEnv(map[string]string{"RUNNER_TOKEN": token}))
			if err == nil || !strings.Contains(err.Error(), "RUNNER_TOKEN") {
				t.Fatalf("loadRunnerConfig(token=%q) err = %v", token, err)
			}
		}
	})

	t.Run("defaults to agy backend and paths", func(t *testing.T) {
		cfg, err := loadRunnerConfig(mapEnv(map[string]string{"RUNNER_TOKEN": validToken}))
		if err != nil {
			t.Fatalf("loadRunnerConfig() error = %v", err)
		}
		if cfg.backendName != "agy" || cfg.backend.Name() != "agy" {
			t.Fatalf("backend = (%q, %q), want agy", cfg.backendName, cfg.backend.Name())
		}
		if cfg.homeDir != "/home/agy" || cfg.workspaceDir != "/tmp/agy-workspaces" || cfg.cliBin != "/opt/agy/agy" {
			t.Fatalf("unexpected default paths: %+v", cfg)
		}
	})

	t.Run("normalizes backend name and applies path overrides", func(t *testing.T) {
		cfg, err := loadRunnerConfig(mapEnv(map[string]string{
			"RUNNER_TOKEN":         validToken,
			"RUNNER_BACKEND":       "  AGY ",
			"RUNNER_HOME":          "/var/lib/cli-home",
			"RUNNER_WORKSPACE_DIR": "/var/tmp/workspaces",
			"RUNNER_CLI_BIN":       "/opt/custom/bin/agy",
		}))
		if err != nil {
			t.Fatalf("loadRunnerConfig() error = %v", err)
		}
		if cfg.backendName != "agy" || cfg.homeDir != "/var/lib/cli-home" ||
			cfg.workspaceDir != "/var/tmp/workspaces" || cfg.cliBin != "/opt/custom/bin/agy" {
			t.Fatalf("unexpected config: %+v", cfg)
		}
		agy, ok := cfg.backend.(*agyBackend)
		if !ok {
			t.Fatalf("expected *agyBackend, got %T", cfg.backend)
		}
		if agy.bin != "/opt/custom/bin/agy" {
			t.Fatalf("agy.bin = %q, want /opt/custom/bin/agy", agy.bin)
		}
		envMap := make(map[string]string, len(agy.env))
		for _, kv := range agy.env {
			k, v, _ := strings.Cut(kv, "=")
			envMap[k] = v
		}
		if envMap["HOME"] != "/var/lib/cli-home" {
			t.Fatalf("HOME = %q, want /var/lib/cli-home", envMap["HOME"])
		}
		if envMap["PATH"] != "/opt/custom/bin:/usr/local/bin:/usr/bin:/bin" {
			t.Fatalf("PATH = %q", envMap["PATH"])
		}
		if envMap["LANG"] != "C.UTF-8" {
			t.Fatalf("LANG = %q", envMap["LANG"])
		}
	})

	t.Run("loads claude backend defaults and isolates ANTHROPIC_API_KEY", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-should-not-leak")
		cfg, err := loadRunnerConfig(mapEnv(map[string]string{
			"RUNNER_TOKEN":      validToken,
			"RUNNER_BACKEND":    "claude",
			"ANTHROPIC_API_KEY": "sk-ant-should-not-leak",
		}))
		if err != nil {
			t.Fatalf("loadRunnerConfig() error = %v", err)
		}
		if cfg.backendName != "claude" || cfg.backend.Name() != "claude" {
			t.Fatalf("backend = (%q, %q), want claude", cfg.backendName, cfg.backend.Name())
		}
		if cfg.homeDir != "/home/claude" || cfg.workspaceDir != "/tmp/claude-workspaces" || cfg.cliBin != "/opt/claude/claude" {
			t.Fatalf("unexpected default claude paths: %+v", cfg)
		}
		claude, ok := cfg.backend.(*claudeBackend)
		if !ok {
			t.Fatalf("expected *claudeBackend, got %T", cfg.backend)
		}
		joined := strings.Join(claude.env, "\n")
		for _, forbidden := range []string{"ANTHROPIC_API_KEY", "RUNNER_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("claude.env unexpectedly contained %s: %v", forbidden, claude.env)
			}
		}
	})

	t.Run("forwards optional CLAUDE_CODE_OAUTH_TOKEN without leaking API key", func(t *testing.T) {
		cfg, err := loadRunnerConfig(mapEnv(map[string]string{
			"RUNNER_TOKEN":            validToken,
			"RUNNER_BACKEND":          "claude",
			"ANTHROPIC_API_KEY":       "sk-ant-secret",
			"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-example",
		}))
		if err != nil {
			t.Fatalf("loadRunnerConfig() error = %v", err)
		}
		claude := cfg.backend.(*claudeBackend)
		joined := strings.Join(claude.env, "\n")
		if !strings.Contains(joined, "CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-example") {
			t.Fatalf("expected CLAUDE_CODE_OAUTH_TOKEN in claude.env: %v", claude.env)
		}
		if strings.Contains(joined, "ANTHROPIC_API_KEY") {
			t.Fatalf("ANTHROPIC_API_KEY leaked into claude.env: %v", claude.env)
		}
	})

	t.Run("loads codex backend defaults and isolates OPENAI_API_KEY and CODEX_API_KEY", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "sk-openai-should-not-leak")
		t.Setenv("CODEX_API_KEY", "sk-codex-should-not-leak")
		cfg, err := loadRunnerConfig(mapEnv(map[string]string{
			"RUNNER_TOKEN":   validToken,
			"RUNNER_BACKEND": "codex",
			"OPENAI_API_KEY": "sk-openai-should-not-leak",
			"CODEX_API_KEY":  "sk-codex-should-not-leak",
		}))
		if err != nil {
			t.Fatalf("loadRunnerConfig() error = %v", err)
		}
		if cfg.backendName != "codex" || cfg.backend.Name() != "codex" {
			t.Fatalf("backend = (%q, %q), want codex", cfg.backendName, cfg.backend.Name())
		}
		if cfg.homeDir != "/home/codex" || cfg.workspaceDir != "/tmp/codex-workspaces" || cfg.cliBin != "/opt/codex/codex" {
			t.Fatalf("unexpected default codex paths: %+v", cfg)
		}
		codex, ok := cfg.backend.(*codexBackend)
		if !ok {
			t.Fatalf("expected *codexBackend, got %T", cfg.backend)
		}
		joined := strings.Join(codex.env, "\n")
		for _, forbidden := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "RUNNER_TOKEN"} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("codex.env unexpectedly contained %s: %v", forbidden, codex.env)
			}
		}
	})

	t.Run("rejects unsupported backend", func(t *testing.T) {
		_, err := loadRunnerConfig(mapEnv(map[string]string{
			"RUNNER_TOKEN":   validToken,
			"RUNNER_BACKEND": "unknown-cli",
		}))
		if err == nil || !strings.Contains(err.Error(), "unsupported RUNNER_BACKEND") ||
			!strings.Contains(err.Error(), "agy") || !strings.Contains(err.Error(), "claude") ||
			!strings.Contains(err.Error(), "codex") {
			t.Fatalf("expected unsupported backend error listing agy, claude, codex, got %v", err)
		}
	})
}

func TestIsolatedEnvExcludesSecretsAndDeduplicatesPath(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-secret")
	t.Setenv("OPENAI_API_KEY", "sk-openai-secret")
	t.Setenv("RUNNER_TOKEN", strings.Repeat("z", 32))

	env := isolatedEnv("/home/cli", "/usr/local/bin/mycli")
	joined := strings.Join(env, "\n")
	for _, secret := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "RUNNER_TOKEN"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("isolatedEnv leaked %s: %v", secret, env)
		}
	}
	want := []string{
		"HOME=/home/cli",
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"LANG=C.UTF-8",
	}
	if strings.Join(env, "|") != strings.Join(want, "|") {
		t.Fatalf("isolatedEnv() = %v, want %v", env, want)
	}
}

func TestRunnerBackendAbstractionAndHTTPStatuses(t *testing.T) {
	t.Run("creates per-context workspace and maps wrapped errLoginRequired to 428", func(t *testing.T) {
		var logs []string
		var gotDir string
		workspaceRoot := t.TempDir()
		svc := &runnerService{
			backend: stubBackend{
				name: "stubcli",
				run: func(_ context.Context, _ turn, runtime turnRuntime) (answer, error) {
					gotDir = runtime.workspaceDir
					_, _ = runtime.stderr.Write([]byte("please run stubcli login\n"))
					return answer{}, fmt.Errorf("stubcli unauthenticated: %w", errLoginRequired)
				},
			},
			workspaceRoot: workspaceRoot,
			logf: func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			},
		}
		handler := runnerHandler("secret-token", svc.runTurn)
		req := httptest.NewRequest(http.MethodPost, "/v1/turn", strings.NewReader(`{"contextId":"ctx-auth","prompt":"hello"}`))
		req.Header.Set("Authorization", "Bearer secret-token")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)

		if recorder.Code != http.StatusPreconditionRequired {
			t.Fatalf("status = %d, want %d", recorder.Code, http.StatusPreconditionRequired)
		}
		wantDir := filepath.Join(workspaceRoot, contextHash("ctx-auth"))
		if gotDir != wantDir {
			t.Fatalf("workspaceDir = %q, want %q", gotDir, wantDir)
		}
		info, err := os.Stat(wantDir)
		if err != nil || !info.IsDir() {
			t.Fatalf("expected workspace directory %q to exist: %v", wantDir, err)
		}
		if len(logs) != 1 || !strings.Contains(logs[0], "stubcli turn failed") || !strings.Contains(logs[0], "please run stubcli login") {
			t.Fatalf("unexpected logs: %v", logs)
		}
	})

	t.Run("returns 429 on concurrent turn and 504 on timeout", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		handler := runnerHandler("secret-token", func(ctx context.Context, input turn) (answer, error) {
			if input.Prompt == "block" {
				close(started)
				<-release
				return answer{SessionID: "s1", Text: "done"}, nil
			}
			<-ctx.Done()
			return answer{}, ctx.Err()
		})

		firstDone := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v1/turn", strings.NewReader(`{"contextId":"ctx-1","prompt":"block"}`))
			req.Header.Set("Authorization", "Bearer secret-token")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			firstDone <- rec.Code
		}()
		<-started

		busyReq := httptest.NewRequest(http.MethodPost, "/v1/turn", strings.NewReader(`{"contextId":"ctx-2","prompt":"hi"}`))
		busyReq.Header.Set("Authorization", "Bearer secret-token")
		busyRec := httptest.NewRecorder()
		handler.ServeHTTP(busyRec, busyReq)
		if busyRec.Code != http.StatusTooManyRequests {
			t.Fatalf("concurrent status = %d, want %d", busyRec.Code, http.StatusTooManyRequests)
		}

		close(release)
		if code := <-firstDone; code != http.StatusOK {
			t.Fatalf("first request status = %d, want %d", code, http.StatusOK)
		}

		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		timeoutReq := httptest.NewRequest(http.MethodPost, "/v1/turn", strings.NewReader(`{"contextId":"ctx-3","prompt":"slow"}`)).WithContext(ctx)
		timeoutReq.Header.Set("Authorization", "Bearer secret-token")
		timeoutRec := httptest.NewRecorder()
		handler.ServeHTTP(timeoutRec, timeoutReq)
		if timeoutRec.Code != http.StatusGatewayTimeout {
			t.Fatalf("timeout status = %d, want %d", timeoutRec.Code, http.StatusGatewayTimeout)
		}
	})

	t.Run("validates backend reply invariants and logs detailedError", func(t *testing.T) {
		var logs []string
		svc := &runnerService{
			backend: stubBackend{
				name: "stubcli",
				run: func(_ context.Context, input turn, _ turnRuntime) (answer, error) {
					switch input.Prompt {
					case "empty-session":
						return answer{SessionID: "", Text: "hi"}, nil
					case "oversized":
						return answer{SessionID: "s1", Text: strings.Repeat("x", maxReplyBytes+1)}, nil
					default:
						return answer{}, acpError{method: "session/prompt", code: -32603, message: "detailed failure"}
					}
				},
			},
			workspaceRoot: t.TempDir(),
			logf: func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			},
		}
		if _, err := svc.runTurn(context.Background(), turn{ContextID: "c1", Prompt: "empty-session"}); err == nil {
			t.Fatal("expected error for empty session ID")
		}
		if _, err := svc.runTurn(context.Background(), turn{ContextID: "c2", Prompt: "oversized"}); err == nil {
			t.Fatal("expected error for oversized reply")
		}
		if _, err := svc.runTurn(context.Background(), turn{ContextID: "c3", Prompt: "acp-err"}); err == nil {
			t.Fatal("expected error for acpError")
		}
		if len(logs) != 3 || !strings.Contains(logs[2], "ACP session/prompt failed (-32603): detailed failure") {
			t.Fatalf("unexpected logs: %v", logs)
		}
	})
}

func TestHelperClaudeProcess(t *testing.T) {
	mode := os.Getenv("CLAUDE_TEST_HELPER_MODE")
	if mode == "" {
		return
	}
	args := flag.Args()
	promptBytes, _ := io.ReadAll(os.Stdin)
	prompt := string(promptBytes)

	var resumeID string
	for i := 0; i < len(args); i++ {
		if args[i] == "--resume" && i+1 < len(args) {
			resumeID = args[i+1]
		}
	}

	switch mode {
	case "echo":
		// Verify text-only safety flags are always present.
		joined := strings.Join(args, "\x00")
		for _, want := range []string{
			"-p",
			"--output-format\x00json",
			"--tools\x00",
			"--strict-mcp-config",
			"--disable-slash-commands",
			"--permission-mode\x00plan",
		} {
			if !strings.Contains(joined, want) {
				_, _ = fmt.Fprintf(os.Stderr, "missing expected flag %q in args %q\n", want, args)
				os.Exit(2)
			}
		}
		sid := resumeID
		if sid == "" {
			sid = "claude-sess-new"
		}
		_ = json.NewEncoder(os.Stdout).Encode(claudeResult{
			Type:      "result",
			Subtype:   "success",
			IsError:   false,
			SessionID: sid,
			Result:    "reply:" + prompt,
		})
		os.Exit(0)

	case "missing-session-fallback":
		if resumeID == "expired-sess" {
			_, _ = fmt.Fprintln(os.Stderr, "No conversation found with session ID: expired-sess")
			os.Exit(1)
		}
		_ = json.NewEncoder(os.Stdout).Encode(claudeResult{
			Type:      "result",
			Subtype:   "success",
			SessionID: "fresh-claude-sess",
			Result:    "recovered:" + prompt,
		})
		os.Exit(0)

	case "resume-internal-error":
		_, _ = fmt.Fprintln(os.Stderr, "fatal: internal store corruption")
		os.Exit(1)

	case "login-required-json":
		// Matches actual `claude -p --output-format json` unauthenticated behavior (exit 1, JSON on stdout, empty stderr).
		_ = json.NewEncoder(os.Stdout).Encode(claudeResult{
			Type:      "result",
			Subtype:   "success",
			IsError:   true,
			SessionID: "temp-sess",
			Result:    "Not logged in · Please run /login",
		})
		os.Exit(1)

	case "login-required-401":
		status := 401
		_ = json.NewEncoder(os.Stdout).Encode(claudeResult{
			Type:           "result",
			Subtype:        "error_during_execution",
			IsError:        true,
			APIErrorStatus: &status,
			Result:         "OAuth token has expired",
		})
		os.Exit(1)

	case "login-required-stderr":
		_, _ = fmt.Fprintln(os.Stderr, "Authentication required: run claude auth login")
		os.Exit(1)

	case "oversized-reply":
		_ = json.NewEncoder(os.Stdout).Encode(claudeResult{
			Type:      "result",
			Subtype:   "success",
			SessionID: "s1",
			Result:    strings.Repeat("a", maxReplyBytes+1),
		})
		os.Exit(0)

	case "oversized-stdout":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), maxClaudeStdoutBytes+1024))
		os.Exit(0)

	case "noisy-crash":
		_, _ = fmt.Fprint(os.Stderr, "OLD_CLAUDE_ERR\n")
		_, _ = fmt.Fprint(os.Stderr, strings.Repeat("e", maxStderrBytes*2))
		_, _ = fmt.Fprint(os.Stderr, "\nCLAUDE_TAIL_MARKER\n")
		os.Exit(1)

	case "json-error-detail":
		_ = json.NewEncoder(os.Stdout).Encode(claudeResult{
			Type:    "result",
			Subtype: "error_during_execution",
			IsError: true,
			Result:  "rate limit reached for model",
		})
		os.Exit(1)

	case "hang":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
}

func TestClaudeBackend(t *testing.T) {
	helperService := func(t *testing.T, mode string, logs *[]string) *runnerService {
		t.Helper()
		return &runnerService{
			backend: &claudeBackend{
				bin:  os.Args[0],
				args: []string{"-test.run=^TestHelperClaudeProcess$", "--"},
				env:  append(os.Environ(), "CLAUDE_TEST_HELPER_MODE="+mode),
			},
			workspaceRoot: t.TempDir(),
			logf: func(format string, args ...any) {
				*logs = append(*logs, fmt.Sprintf(format, args...))
			},
		}
	}

	t.Run("creates session, enforces safety flags, and passes dash-prefixed prompt via stdin", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "echo", &logs)
		got, err := svc.runTurn(context.Background(), turn{ContextID: "ctx-1", Prompt: "--not-a-flag hello"})
		if err != nil {
			t.Fatalf("runTurn() error = %v (logs=%v)", err, logs)
		}
		if got != (answer{SessionID: "claude-sess-new", Text: "reply:--not-a-flag hello"}) {
			t.Fatalf("runTurn() = %+v", got)
		}
		if len(logs) != 0 {
			t.Fatalf("expected no logs on success, got %v", logs)
		}
	})

	t.Run("resumes existing session", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "echo", &logs)
		got, err := svc.runTurn(context.Background(), turn{
			ContextID: "ctx-1",
			SessionID: "existing-claude-sess",
			Prompt:    "follow up",
		})
		if err != nil {
			t.Fatalf("runTurn() error = %v", err)
		}
		if got != (answer{SessionID: "existing-claude-sess", Text: "reply:follow up"}) {
			t.Fatalf("runTurn() = %+v", got)
		}
	})

	t.Run("falls back to fresh session when resume session is missing", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "missing-session-fallback", &logs)
		got, err := svc.runTurn(context.Background(), turn{
			ContextID: "ctx-1",
			SessionID: "expired-sess",
			Prompt:    "hello again",
		})
		if err != nil {
			t.Fatalf("runTurn() error = %v (logs=%v)", err, logs)
		}
		if got != (answer{SessionID: "fresh-claude-sess", Text: "recovered:hello again"}) {
			t.Fatalf("runTurn() = %+v", got)
		}
		if len(logs) != 0 {
			t.Fatalf("expected no logs after successful fallback, got %v", logs)
		}
	})

	t.Run("does not fall back on internal resume failure", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "resume-internal-error", &logs)
		_, err := svc.runTurn(context.Background(), turn{
			ContextID: "ctx-1",
			SessionID: "existing-sess",
			Prompt:    "hello",
		})
		if err == nil {
			t.Fatal("expected error on internal resume failure")
		}
		if len(logs) != 1 || !strings.Contains(logs[0], "claude turn failed") || !strings.Contains(logs[0], "internal store corruption") {
			t.Fatalf("unexpected logs: %v", logs)
		}
	})

	t.Run("maps unauthenticated responses to errLoginRequired and HTTP 428", func(t *testing.T) {
		for _, mode := range []string{"login-required-json", "login-required-401", "login-required-stderr"} {
			t.Run(mode, func(t *testing.T) {
				var logs []string
				svc := helperService(t, mode, &logs)
				handler := runnerHandler("secret-token", svc.runTurn)
				req := httptest.NewRequest(http.MethodPost, "/v1/turn",
					strings.NewReader(`{"contextId":"ctx-auth","sessionId":"existing-sess","prompt":"hello"}`))
				req.Header.Set("Authorization", "Bearer secret-token")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				if rec.Code != http.StatusPreconditionRequired {
					t.Fatalf("status = %d, want %d (body=%q, logs=%v)", rec.Code, http.StatusPreconditionRequired, rec.Body.String(), logs)
				}
			})
		}
	})

	t.Run("rejects oversized reply and oversized stdout", func(t *testing.T) {
		for _, mode := range []string{"oversized-reply", "oversized-stdout"} {
			t.Run(mode, func(t *testing.T) {
				var logs []string
				svc := helperService(t, mode, &logs)
				_, err := svc.runTurn(context.Background(), turn{ContextID: "ctx-size", Prompt: "hi"})
				if err == nil || !strings.Contains(err.Error(), "size limit") {
					t.Fatalf("expected size limit error, got %v", err)
				}
			})
		}
	})

	t.Run("logs truncated stderr tail and JSON error details while hiding them from HTTP response", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "noisy-crash", &logs)
		handler := runnerHandler("secret-token", svc.runTurn)
		req := httptest.NewRequest(http.MethodPost, "/v1/turn", strings.NewReader(`{"contextId":"ctx-err","prompt":"hi"}`))
		req.Header.Set("Authorization", "Bearer secret-token")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
		}
		if strings.Contains(rec.Body.String(), "CLAUDE_TAIL_MARKER") {
			t.Fatalf("stderr leaked in HTTP response: %q", rec.Body.String())
		}
		if len(logs) != 1 || !strings.Contains(logs[0], "stderr (truncated):") ||
			!strings.Contains(logs[0], "CLAUDE_TAIL_MARKER") || strings.Contains(logs[0], "OLD_CLAUDE_ERR") {
			t.Fatalf("unexpected stderr logs: %v", logs)
		}

		var detailLogs []string
		detailSvc := helperService(t, "json-error-detail", &detailLogs)
		if _, err := detailSvc.runTurn(context.Background(), turn{ContextID: "ctx-detail", Prompt: "hi"}); err == nil {
			t.Fatal("expected error for JSON error result")
		}
		if len(detailLogs) != 1 || !strings.Contains(detailLogs[0], "rate limit reached for model") {
			t.Fatalf("expected JSON error detail in runner logs, got %v", detailLogs)
		}
	})

	t.Run("honors turn timeout", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "hang", &logs)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := svc.runTurn(ctx, turn{ContextID: "ctx-timeout", Prompt: "hi"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})
}

func TestHelperCodexProcess(t *testing.T) {
	mode := os.Getenv("CODEX_TEST_HELPER_MODE")
	if mode == "" {
		return
	}
	args := flag.Args()
	promptBytes, _ := io.ReadAll(os.Stdin)
	prompt := string(promptBytes)

	isResume := false
	var resumeID string
	for i := 0; i < len(args); i++ {
		if args[i] == "resume" {
			isResume = true
			if i+3 < len(args) {
				// resume --json --skip-git-repo-check <session_id> -
				resumeID = args[len(args)-2]
			}
			break
		}
	}

	switch mode {
	case "echo":
		// Verify safety flags and stdin prompt marker are always present.
		joined := strings.Join(args, "\x00")
		for _, want := range []string{
			"-a\x00never",
			"-s\x00read-only",
			"exec",
			"--json",
			"--skip-git-repo-check",
		} {
			if !strings.Contains(joined, want) {
				_, _ = fmt.Fprintf(os.Stderr, "missing expected flag %q in args %q\n", want, args)
				os.Exit(2)
			}
		}
		if len(args) == 0 || args[len(args)-1] != "-" {
			_, _ = fmt.Fprintf(os.Stderr, "expected '-' stdin prompt marker at end of args %q\n", args)
			os.Exit(2)
		}
		enc := json.NewEncoder(os.Stdout)
		if !isResume {
			_ = enc.Encode(map[string]any{"type": "thread.started", "thread_id": "codex-thread-new"})
		}
		_ = enc.Encode(map[string]any{"type": "turn.started"})
		_ = enc.Encode(map[string]any{
			"type": "item.completed",
			"item": map[string]any{"id": "item_0", "type": "reasoning", "text": "internal thought"},
		})
		_ = enc.Encode(map[string]any{
			"type": "item.completed",
			"item": map[string]any{"id": "item_1", "type": "agent_message", "text": "reply:" + prompt},
		})
		_ = enc.Encode(map[string]any{"type": "turn.completed"})
		os.Exit(0)

	case "missing-session-fallback":
		if isResume && resumeID == "expired-thread" {
			_, _ = fmt.Fprintln(os.Stderr, "Error: No recorded session found for expired-thread")
			os.Exit(1)
		}
		enc := json.NewEncoder(os.Stdout)
		_ = enc.Encode(map[string]any{"type": "thread.started", "thread_id": "fresh-codex-thread"})
		_ = enc.Encode(map[string]any{
			"type": "item.completed",
			"item": map[string]any{"id": "item_1", "type": "agent_message", "text": "recovered:" + prompt},
		})
		_ = enc.Encode(map[string]any{"type": "turn.completed"})
		os.Exit(0)

	case "resume-internal-error":
		_, _ = fmt.Fprintln(os.Stderr, "Error: state db locked")
		os.Exit(1)

	case "login-required-stderr":
		// Matches actual `codex exec` unauthenticated stderr.
		_, _ = fmt.Fprintln(os.Stderr, "Error: Not logged in. Run `codex login` or set CODEX_API_KEY.")
		os.Exit(1)

	case "login-required-event":
		enc := json.NewEncoder(os.Stdout)
		_ = enc.Encode(map[string]any{"type": "thread.started", "thread_id": "t1"})
		_ = enc.Encode(map[string]any{
			"type":  "turn.failed",
			"error": map[string]any{"message": "401 Unauthorized: OAuth token expired"},
		})
		os.Exit(1)

	case "oversized-reply":
		enc := json.NewEncoder(os.Stdout)
		_ = enc.Encode(map[string]any{"type": "thread.started", "thread_id": "t1"})
		_ = enc.Encode(map[string]any{
			"type": "item.completed",
			"item": map[string]any{"id": "item_1", "type": "agent_message", "text": strings.Repeat("a", maxReplyBytes+1)},
		})
		os.Exit(0)

	case "oversized-line":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), maxCodexLineBytes+1024))
		_, _ = os.Stdout.Write([]byte("\n"))
		os.Exit(0)

	case "noisy-crash":
		_, _ = fmt.Fprint(os.Stderr, "OLD_CODEX_ERR\n")
		_, _ = fmt.Fprint(os.Stderr, strings.Repeat("e", maxStderrBytes*2))
		_, _ = fmt.Fprint(os.Stderr, "\nCODEX_TAIL_MARKER\n")
		os.Exit(1)

	case "turn-failed-detail":
		enc := json.NewEncoder(os.Stdout)
		_ = enc.Encode(map[string]any{"type": "thread.started", "thread_id": "t1"})
		_ = enc.Encode(map[string]any{
			"type":  "turn.failed",
			"error": map[string]any{"message": "upstream capacity exceeded"},
		})
		os.Exit(1)

	case "hang":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
}

func TestCodexBackend(t *testing.T) {
	helperService := func(t *testing.T, mode string, logs *[]string) *runnerService {
		t.Helper()
		return &runnerService{
			backend: &codexBackend{
				bin:  os.Args[0],
				args: []string{"-test.run=^TestHelperCodexProcess$", "--"},
				env:  append(os.Environ(), "CODEX_TEST_HELPER_MODE="+mode),
			},
			workspaceRoot: t.TempDir(),
			logf: func(format string, args ...any) {
				*logs = append(*logs, fmt.Sprintf(format, args...))
			},
		}
	}

	t.Run("creates thread, enforces safety flags, ignores reasoning, and passes dash-prefixed prompt via stdin", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "echo", &logs)
		got, err := svc.runTurn(context.Background(), turn{ContextID: "ctx-1", Prompt: "--not-a-flag hello"})
		if err != nil {
			t.Fatalf("runTurn() error = %v (logs=%v)", err, logs)
		}
		if got != (answer{SessionID: "codex-thread-new", Text: "reply:--not-a-flag hello"}) {
			t.Fatalf("runTurn() = %+v", got)
		}
		if len(logs) != 0 {
			t.Fatalf("expected no logs on success, got %v", logs)
		}
	})

	t.Run("resumes existing thread", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "echo", &logs)
		got, err := svc.runTurn(context.Background(), turn{
			ContextID: "ctx-1",
			SessionID: "existing-codex-thread",
			Prompt:    "follow up",
		})
		if err != nil {
			t.Fatalf("runTurn() error = %v (logs=%v)", err, logs)
		}
		if got != (answer{SessionID: "existing-codex-thread", Text: "reply:follow up"}) {
			t.Fatalf("runTurn() = %+v", got)
		}
	})

	t.Run("falls back to fresh thread when resumed session is missing", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "missing-session-fallback", &logs)
		got, err := svc.runTurn(context.Background(), turn{
			ContextID: "ctx-1",
			SessionID: "expired-thread",
			Prompt:    "hello again",
		})
		if err != nil {
			t.Fatalf("runTurn() error = %v (logs=%v)", err, logs)
		}
		if got != (answer{SessionID: "fresh-codex-thread", Text: "recovered:hello again"}) {
			t.Fatalf("runTurn() = %+v", got)
		}
		if len(logs) != 0 {
			t.Fatalf("expected no logs after successful fallback, got %v", logs)
		}
	})

	t.Run("does not fall back on internal resume failure", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "resume-internal-error", &logs)
		_, err := svc.runTurn(context.Background(), turn{
			ContextID: "ctx-1",
			SessionID: "existing-thread",
			Prompt:    "hello",
		})
		if err == nil {
			t.Fatal("expected error on internal resume failure")
		}
		if len(logs) != 1 || !strings.Contains(logs[0], "codex turn failed") || !strings.Contains(logs[0], "state db locked") {
			t.Fatalf("unexpected logs: %v", logs)
		}
	})

	t.Run("maps unauthenticated responses to errLoginRequired and HTTP 428", func(t *testing.T) {
		for _, mode := range []string{"login-required-stderr", "login-required-event"} {
			t.Run(mode, func(t *testing.T) {
				var logs []string
				svc := helperService(t, mode, &logs)
				handler := runnerHandler("secret-token", svc.runTurn)
				req := httptest.NewRequest(http.MethodPost, "/v1/turn",
					strings.NewReader(`{"contextId":"ctx-auth","sessionId":"existing-thread","prompt":"hello"}`))
				req.Header.Set("Authorization", "Bearer secret-token")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				if rec.Code != http.StatusPreconditionRequired {
					t.Fatalf("status = %d, want %d (body=%q, logs=%v)", rec.Code, http.StatusPreconditionRequired, rec.Body.String(), logs)
				}
			})
		}
	})

	t.Run("rejects oversized reply and oversized stdout line", func(t *testing.T) {
		for _, mode := range []string{"oversized-reply", "oversized-line"} {
			t.Run(mode, func(t *testing.T) {
				var logs []string
				svc := helperService(t, mode, &logs)
				_, err := svc.runTurn(context.Background(), turn{ContextID: "ctx-size", Prompt: "hi"})
				if err == nil || !strings.Contains(err.Error(), "size limit") {
					t.Fatalf("expected size limit error, got %v", err)
				}
			})
		}
	})

	t.Run("logs truncated stderr tail and turn.failed details while hiding them from HTTP response", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "noisy-crash", &logs)
		handler := runnerHandler("secret-token", svc.runTurn)
		req := httptest.NewRequest(http.MethodPost, "/v1/turn", strings.NewReader(`{"contextId":"ctx-err","prompt":"hi"}`))
		req.Header.Set("Authorization", "Bearer secret-token")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
		}
		if strings.Contains(rec.Body.String(), "CODEX_TAIL_MARKER") {
			t.Fatalf("stderr leaked in HTTP response: %q", rec.Body.String())
		}
		if len(logs) != 1 || !strings.Contains(logs[0], "stderr (truncated):") ||
			!strings.Contains(logs[0], "CODEX_TAIL_MARKER") || strings.Contains(logs[0], "OLD_CODEX_ERR") {
			t.Fatalf("unexpected stderr logs: %v", logs)
		}

		var detailLogs []string
		detailSvc := helperService(t, "turn-failed-detail", &detailLogs)
		if _, err := detailSvc.runTurn(context.Background(), turn{ContextID: "ctx-detail", Prompt: "hi"}); err == nil {
			t.Fatal("expected error for turn.failed")
		}
		if len(detailLogs) != 1 || !strings.Contains(detailLogs[0], "upstream capacity exceeded") {
			t.Fatalf("expected turn.failed detail in runner logs, got %v", detailLogs)
		}
	})

	t.Run("honors turn timeout", func(t *testing.T) {
		var logs []string
		svc := helperService(t, "hang", &logs)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := svc.runTurn(ctx, turn{ContextID: "ctx-timeout", Prompt: "hi"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})
}
