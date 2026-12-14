package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
)

const maxCodexLineBytes = 6*maxReplyBytes + 64*1024

type codexError struct {
	summary string
	detail  string
}

func (e codexError) Error() string {
	return e.summary
}

func (e codexError) LogDetail() string {
	detail := strings.TrimSpace(e.detail)
	if detail == "" {
		return e.summary
	}
	return e.summary + ": " + detail
}

type codexEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id,omitempty"`
	Message  string `json:"message,omitempty"`
	Error    *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Item *struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item,omitempty"`
}

func codexCombinedErrorText(eventMsg, stderrText string) string {
	var parts []string
	if strings.TrimSpace(eventMsg) != "" {
		parts = append(parts, eventMsg)
	}
	if strings.TrimSpace(stderrText) != "" {
		parts = append(parts, stderrText)
	}
	return strings.ToLower(strings.Join(parts, "\n"))
}

func isCodexLoginRequired(eventMsg, stderrText string) bool {
	combined := codexCombinedErrorText(eventMsg, stderrText)
	for _, phrase := range []string{
		"not logged in",
		"codex login",
		"login required",
		"authentication required",
		"authentication failed",
		"failed to authenticate",
		"token expired",
		"token has expired",
		"refresh token",
		"invalid_grant",
		"invalid bearer",
		"re-authenticate",
		"401 unauthorized",
		"status 401",
		"http 401",
	} {
		if strings.Contains(combined, phrase) {
			return true
		}
	}
	return false
}

func isCodexSessionMissing(eventMsg, stderrText string) bool {
	combined := codexCombinedErrorText(eventMsg, stderrText)
	for _, phrase := range []string{
		"no recorded session",
		"session not found",
		"no such session",
		"unknown session",
		"invalid session",
		"could not find session",
		"conversation not found",
		"thread not found",
		"no conversation found",
		"rollout not found",
		"missing rollout",
	} {
		if strings.Contains(combined, phrase) {
			return true
		}
	}
	return false
}

func codexErrorDetail(eventMsg string, waitErr error) string {
	var parts []string
	if msg := strings.TrimSpace(eventMsg); msg != "" {
		parts = append(parts, msg)
	}
	if waitErr != nil {
		parts = append(parts, waitErr.Error())
	}
	return strings.Join(parts, "; ")
}

type codexBackend struct {
	bin  string
	args []string
	env  []string
}

func newCodexBackend(cfg backendConfig) (Backend, error) {
	return &codexBackend{
		bin: cfg.cliBin,
		env: isolatedEnv(cfg.homeDir, cfg.cliBin),
	}, nil
}

func (*codexBackend) Name() string {
	return "codex"
}

func (b *codexBackend) commandArgs(sessionID string) []string {
	args := make([]string, 0, len(b.args)+11)
	args = append(args, b.args...)
	args = append(args,
		"-a", "never",
		"-s", "read-only",
		"exec",
	)
	if sessionID != "" {
		args = append(args,
			"resume",
			"--json",
			"--skip-git-repo-check",
			sessionID,
			"-",
		)
		return args
	}
	args = append(args,
		"--json",
		"--skip-git-repo-check",
		"-",
	)
	return args
}

func (b *codexBackend) RunTurn(ctx context.Context, request turn, runtime turnRuntime) (answer, error) {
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

func (b *codexBackend) runOnce(ctx context.Context, sessionID, prompt string, runtime turnRuntime) (answer, bool, error) {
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

	resolvedSessionID := sessionID
	var reply strings.Builder
	var replyTooLarge bool
	var eventErrMsg string
	var validEvents int

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 4096), maxCodexLineBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev codexEvent
		if json.Unmarshal(line, &ev) != nil || ev.Type == "" {
			continue
		}
		validEvents++
		switch ev.Type {
		case "thread.started":
			if ev.ThreadID != "" {
				resolvedSessionID = ev.ThreadID
			}
		case "item.completed":
			if ev.Item == nil || ev.Item.Type != "agent_message" || ev.Item.Text == "" {
				continue
			}
			sep := ""
			if reply.Len() > 0 {
				sep = "\n\n"
			}
			if reply.Len()+len(sep)+len(ev.Item.Text) > maxReplyBytes {
				replyTooLarge = true
				break
			}
			reply.WriteString(sep)
			reply.WriteString(ev.Item.Text)
		case "turn.failed":
			if ev.Error != nil && strings.TrimSpace(ev.Error.Message) != "" {
				eventErrMsg = ev.Error.Message
			} else if strings.TrimSpace(ev.Message) != "" {
				eventErrMsg = ev.Message
			} else if eventErrMsg == "" {
				eventErrMsg = "turn failed"
			}
		case "error":
			if strings.TrimSpace(ev.Message) != "" {
				eventErrMsg = ev.Message
			} else if ev.Error != nil && strings.TrimSpace(ev.Error.Message) != "" {
				eventErrMsg = ev.Error.Message
			}
		}
		if replyTooLarge {
			break
		}
	}

	scanErr := scanner.Err()
	if replyTooLarge || errors.Is(scanErr, bufio.ErrTooLong) {
		_ = command.Process.Kill()
		_ = command.Wait()
		return answer{}, false, errors.New("codex reply exceeded the size limit")
	}
	if scanErr != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		if ctx.Err() != nil {
			return answer{}, false, ctx.Err()
		}
		return answer{}, false, scanErr
	}

	waitErr := command.Wait()
	stderrTail, _ := attemptStderr.Snapshot()

	if waitErr != nil || eventErrMsg != "" {
		if ctx.Err() != nil {
			return answer{}, false, ctx.Err()
		}
		if isCodexLoginRequired(eventErrMsg, stderrTail) {
			return answer{}, false, errLoginRequired
		}
		if sessionID != "" && isCodexSessionMissing(eventErrMsg, stderrTail) {
			return answer{}, true, codexError{
				summary: "codex session missing",
				detail:  codexErrorDetail(eventErrMsg, waitErr),
			}
		}
		return answer{}, false, codexError{
			summary: "codex turn failed",
			detail:  codexErrorDetail(eventErrMsg, waitErr),
		}
	}
	if validEvents == 0 {
		return answer{}, false, errors.New("codex returned invalid JSONL output")
	}
	if resolvedSessionID == "" {
		return answer{}, false, errors.New("codex returned an empty session ID")
	}
	if reply.Len() == 0 {
		return answer{}, false, errors.New("codex returned an empty reply")
	}
	return answer{SessionID: resolvedSessionID, Text: reply.String()}, false, nil
}
