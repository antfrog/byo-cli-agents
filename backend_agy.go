package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

type acpError struct {
	method  string
	code    int
	message string
}

func (e acpError) Error() string {
	return fmt.Sprintf("ACP %s failed (%d)", e.method, e.code)
}

func (e acpError) LogDetail() string {
	msg := strings.TrimSpace(e.message)
	if msg == "" {
		return e.Error()
	}
	return e.Error() + ": " + msg
}

func shouldTrySessionLoad(err error) bool {
	var rpcErr acpError
	if !errors.As(err, &rpcErr) {
		return false
	}
	return strings.Contains(strings.ToLower(rpcErr.message), "session/load")
}

func isSessionMissing(err error) bool {
	var rpcErr acpError
	if !errors.As(err, &rpcErr) {
		return false
	}
	if rpcErr.code == -32002 {
		return true
	}
	if rpcErr.code == -32603 {
		return false
	}
	msg := strings.ToLower(rpcErr.message)
	for _, phrase := range []string{"not found", "expired", "no such session", "unknown session", "invalid session"} {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}

type acpMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type acpClient struct {
	input  *json.Encoder
	output *bufio.Scanner
	nextID int
}

func (c *acpClient) call(method string, params, result any, onUpdate func(json.RawMessage)) error {
	c.nextID++
	id := json.RawMessage(fmt.Sprint(c.nextID))
	data, err := json.Marshal(params)
	if err != nil {
		return err
	}
	if err := c.input.Encode(acpMessage{JSONRPC: "2.0", ID: id, Method: method, Params: data}); err != nil {
		return err
	}
	for c.output.Scan() {
		var message acpMessage
		if err := json.Unmarshal(c.output.Bytes(), &message); err != nil {
			return err
		}
		if message.Method != "" {
			switch {
			case message.Method == "session/update" && onUpdate != nil:
				onUpdate(message.Params)
			case message.Method == "session/request_permission" && len(message.ID) != 0:
				reply := acpMessage{JSONRPC: "2.0", ID: message.ID, Result: json.RawMessage(`{"outcome":{"outcome":"cancelled"}}`)}
				if err := c.input.Encode(reply); err != nil {
					return err
				}
			case len(message.ID) != 0:
				reply := map[string]any{"jsonrpc": "2.0", "id": message.ID, "error": map[string]any{"code": -32601, "message": "unsupported client method"}}
				if err := c.input.Encode(reply); err != nil {
					return err
				}
			}
			continue
		}
		if string(message.ID) != string(id) {
			continue
		}
		if message.Error != nil {
			if message.Error.Code == -32000 && strings.Contains(strings.ToLower(message.Error.Message), "authentication required") {
				return errLoginRequired
			}
			return acpError{method: method, code: message.Error.Code, message: message.Error.Message}
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(message.Result, result)
	}
	if err := c.output.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

type agyBackend struct {
	bin  string
	args []string
	env  []string
}

func newAgyBackend(cfg backendConfig) (Backend, error) {
	return &agyBackend{
		bin:  cfg.cliBin,
		args: []string{"acp"},
		env:  isolatedEnv(cfg.homeDir, cfg.cliBin),
	}, nil
}

func (*agyBackend) Name() string {
	return "agy"
}

func (b *agyBackend) RunTurn(ctx context.Context, request turn, runtime turnRuntime) (answer, error) {
	command := exec.CommandContext(ctx, b.bin, b.args...)
	command.Dir = runtime.workspaceDir
	command.Env = b.env
	if runtime.stderr != nil {
		command.Stderr = runtime.stderr
	}
	stdin, err := command.StdinPipe()
	if err != nil {
		return answer{}, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return answer{}, err
	}
	if err = command.Start(); err != nil {
		return answer{}, err
	}
	defer func() {
		_ = stdin.Close()
		_ = command.Process.Kill()
		_ = command.Wait()
	}()

	client := acpClient{input: json.NewEncoder(stdin), output: bufio.NewScanner(stdout)}
	client.output.Buffer(make([]byte, 4096), maxReplyBytes)
	return promptACP(&client, runtime.workspaceDir, request)
}

func promptACP(client *acpClient, dir string, request turn) (answer, error) {
	var initialization struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	if err := client.call("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, &initialization, nil); err != nil {
		return answer{}, err
	}
	if initialization.ProtocolVersion != 1 {
		return answer{}, errors.New("unsupported ACP protocol version")
	}

	sessionID := request.SessionID
	if sessionID != "" {
		resumeParams := map[string]any{"cwd": dir, "mcpServers": []any{}, "sessionId": sessionID}
		if err := client.call("session/resume", resumeParams, nil, nil); err != nil {
			if shouldTrySessionLoad(err) {
				err = client.call("session/load", resumeParams, nil, nil)
			}
			if err != nil {
				if !isSessionMissing(err) {
					return answer{}, err
				}
				sessionID = ""
			}
		}
	}
	if sessionID == "" {
		var session struct {
			SessionID string `json:"sessionId"`
		}
		newParams := map[string]any{"cwd": dir, "mcpServers": []any{}}
		if err := client.call("session/new", newParams, &session, nil); err != nil {
			return answer{}, err
		}
		sessionID = session.SessionID
	}
	if sessionID == "" {
		return answer{}, errors.New("ACP returned an empty session ID")
	}
	if err := client.call("session/set_mode", map[string]string{"sessionId": sessionID, "modeId": "plan"}, nil, nil); err != nil {
		return answer{}, err
	}

	var reply strings.Builder
	var replyTooLarge bool
	var stopped struct {
		Reason string `json:"stopReason"`
	}
	promptParams := map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]string{{"type": "text", "text": request.Prompt}},
	}
	err := client.call("session/prompt", promptParams, &stopped, func(raw json.RawMessage) {
		var event struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				Kind    string `json:"sessionUpdate"`
				Content struct {
					Text string `json:"text"`
					Type string `json:"type"`
				} `json:"content"`
			} `json:"update"`
		}
		if json.Unmarshal(raw, &event) != nil || event.SessionID != sessionID ||
			event.Update.Kind != "agent_message_chunk" || event.Update.Content.Type != "text" {
			return
		}
		if reply.Len()+len(event.Update.Content.Text) > maxReplyBytes {
			replyTooLarge = true
			return
		}
		reply.WriteString(event.Update.Content.Text)
	})
	if err != nil {
		return answer{}, err
	}
	if replyTooLarge {
		return answer{}, errors.New("agy reply exceeded the size limit")
	}
	if stopped.Reason != "end_turn" || reply.Len() == 0 {
		return answer{}, errors.New("agy did not complete the turn")
	}
	return answer{SessionID: sessionID, Text: reply.String()}, nil
}
