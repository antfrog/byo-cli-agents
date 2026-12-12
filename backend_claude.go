package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

const maxClaudeStdoutBytes = 6*maxReplyBytes + 64*1024

type claudeError struct {
	summary string
	detail  string
}

func (e claudeError) Error() string {
	return e.summary
}

func (e claudeError) LogDetail() string {
	detail := strings.TrimSpace(e.detail)
	if detail == "" {
		return e.summary
	}
	return e.summary + ": " + detail
}

type claudeResult struct {
	Type           string   `json:"type"`
	Subtype        string   `json:"subtype"`
	IsError        bool     `json:"is_error"`
	Result         string   `json:"result"`
	SessionID      string   `json:"session_id"`
	APIErrorStatus *int     `json:"api_error_status,omitempty"`
	Errors         []string `json:"errors,omitempty"`
}

func parseClaudeOutput(raw []byte) (claudeResult, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return claudeResult{}, false
	}
	var res claudeResult
	if json.Unmarshal(trimmed, &res) == nil &&
		(res.Type != "" || res.SessionID != "" || res.Result != "" || res.IsError || len(res.Errors) > 0) {
		return res, true
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 {
			continue
		}
		res = claudeResult{}
		if json.Unmarshal(line, &res) == nil &&
			(res.Type == "result" || res.SessionID != "" || res.Result != "" || res.IsError || len(res.Errors) > 0) {
			return res, true
		}
	}
	return claudeResult{}, false
}

func claudeCombinedErrorText(res *claudeResult, stderrText string) string {
	var parts []string
	if res != nil {
		if strings.TrimSpace(res.Result) != "" {
			parts = append(parts, res.Result)
		}
		for _, item := range res.Errors {
			if strings.TrimSpace(item) != "" {
				parts = append(parts, item)
			}
		}
	}
	if strings.TrimSpace(stderrText) != "" {
		parts = append(parts, stderrText)
	}
	return strings.ToLower(strings.Join(parts, "\n"))
}

func isClaudeLoginRequired(res *claudeResult, stderrText string) bool {
	if res != nil && res.APIErrorStatus != nil && *res.APIErrorStatus == 401 {
		return true
	}
	combined := claudeCombinedErrorText(res, stderrText)
	for _, phrase := range []string{
		"not logged in",
		"please run /login",
		"claude auth login",
		"oauth token has expired",
		"oauth token expired",
		"token has expired",
		"invalid oauth",
		"invalid bearer token",
		"authentication_error",
		"authentication required",
		"failed to authenticate",
		"re-authenticate",
		"login required",
	} {
		if strings.Contains(combined, phrase) {
			return true
		}
	}
	return false
}

func isClaudeSessionMissing(res *claudeResult, stderrText string) bool {
	combined := claudeCombinedErrorText(res, stderrText)
	for _, phrase := range []string{
		"no conversation found",
		"conversation not found",
		"session not found",
		"no such session",
		"unknown session",
		"invalid session",
		"could not find session",
	} {
		if strings.Contains(combined, phrase) {
			return true
		}
	}
	return false
}

func claudeErrorDetail(res *claudeResult, waitErr error) string {
	var parts []string
	if res != nil {
		if msg := strings.TrimSpace(res.Result); msg != "" {
			parts = append(parts, msg)
		}
		for _, item := range res.Errors {
			if msg := strings.TrimSpace(item); msg != "" {
				parts = append(parts, msg)
			}
		}
		if res.Subtype != "" && res.Subtype != "success" {
			parts = append(parts, "subtype="+res.Subtype)
		}
	}
	if waitErr != nil {
		parts = append(parts, waitErr.Error())
	}
	return strings.Join(parts, "; ")
}

type claudeBackend struct {
	bin  string
	args []string
	env  []string
}

func newClaudeBackend(cfg backendConfig) (Backend, error) {
	env := isolatedEnv(cfg.homeDir, cfg.cliBin)
	if cfg.getenv != nil {
		if oauthToken := strings.TrimSpace(cfg.getenv("CLAUDE_CODE_OAUTH_TOKEN")); oauthToken != "" {
			env = append(env, "CLAUDE_CODE_OAUTH_TOKEN="+oauthToken)
		}
	}
	return &claudeBackend{
		bin: cfg.cliBin,
		env: env,
	}, nil
}

func (*claudeBackend) Name() string {
	return "claude"
}

func (b *claudeBackend) commandArgs(sessionID string) []string {
	args := make([]string, 0, len(b.args)+11)
	args = append(args, b.args...)
	args = append(args,
		"-p",
		"--output-format", "json",
		"--tools", "",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--permission-mode", "plan",
	)
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	return args
}

func (b *claudeBackend) RunTurn(ctx context.Context, request turn, runtime turnRuntime) (answer, error) {
	if request.SessionID != "" {
		reply, retryFresh, err := b.runOnce(ctx, request.SessionID, request.Prompt, runtime)
		if err == nil {
			return reply, nil
		}
		if !retryFresh {
			return answer{}, err
		}
	}
	reply, _, err := b.runOnce(ctx, "", request.Prompt, runtime)
	return reply, err
}

func (b *claudeBackend) runOnce(ctx context.Context, sessionID, prompt string, runtime turnRuntime) (answer, bool, error) {
	attemptStderr := newTailBuffer(maxStderrBytes)
	var stderrWriter io.Writer = attemptStderr
	if runtime.stderr != nil {
		stderrWriter = io.MultiWriter(runtime.stderr, attemptStderr)
	}

	command := exec.CommandContext(ctx, b.bin, b.commandArgs(sessionID)...)
	command.Dir = runtime.workspaceDir
	command.Env = b.env
	command.Stdin = strings.NewReader(prompt)
	command.Stderr = stderrWriter

	stdout, err := command.StdoutPipe()
	if err != nil {
		return answer{}, false, err
	}
	if err = command.Start(); err != nil {
		return answer{}, false, err
	}

	rawStdout, readErr := io.ReadAll(io.LimitReader(stdout, maxClaudeStdoutBytes+1))
	if readErr != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		if ctx.Err() != nil {
			return answer{}, false, ctx.Err()
		}
		return answer{}, false, readErr
	}
	if len(rawStdout) > maxClaudeStdoutBytes {
		_ = command.Process.Kill()
		_ = command.Wait()
		return answer{}, false, errors.New("claude reply exceeded the size limit")
	}

	waitErr := command.Wait()
	res, parsed := parseClaudeOutput(rawStdout)
	var resPtr *claudeResult
	if parsed {
		resPtr = &res
	}
	stderrTail, _ := attemptStderr.Snapshot()

	if waitErr != nil || (parsed && res.IsError) {
		if ctx.Err() != nil {
			return answer{}, false, ctx.Err()
		}
		if isClaudeLoginRequired(resPtr, stderrTail) {
			return answer{}, false, errLoginRequired
		}
		if sessionID != "" && isClaudeSessionMissing(resPtr, stderrTail) {
			return answer{}, true, claudeError{
				summary: "claude session missing",
				detail:  claudeErrorDetail(resPtr, waitErr),
			}
		}
		return answer{}, false, claudeError{
			summary: "claude turn failed",
			detail:  claudeErrorDetail(resPtr, waitErr),
		}
	}
	if !parsed {
		return answer{}, false, errors.New("claude returned invalid JSON output")
	}
	if res.SessionID == "" {
		return answer{}, false, errors.New("claude returned an empty session ID")
	}
	if len(res.Result) > maxReplyBytes {
		return answer{}, false, errors.New("claude reply exceeded the size limit")
	}
	if res.Result == "" {
		return answer{}, false, fmt.Errorf("claude returned an empty reply")
	}
	return answer{SessionID: res.SessionID, Text: res.Result}, false, nil
}
