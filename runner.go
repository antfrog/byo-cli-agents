package main

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const maxStderrBytes = 8 << 10

var errLoginRequired = errors.New("CLI OAuth login required")

type detailedError interface {
	error
	LogDetail() string
}

type turnRuntime struct {
	workspaceDir string
	stderr       *tailBuffer
}

// Backend encapsulates a CLI agent driver invoked by the runner.
type Backend interface {
	Name() string
	RunTurn(ctx context.Context, request turn, runtime turnRuntime) (answer, error)
}

type backendConfig struct {
	homeDir string
	cliBin  string
	getenv  func(string) string
}

type backendSpec struct {
	defaultHomeDir      string
	defaultWorkspaceDir string
	defaultCLIBin       string
	newBackend          func(backendConfig) (Backend, error)
}

var backendSpecs = map[string]backendSpec{
	"agy": {
		defaultHomeDir:      "/home/agy",
		defaultWorkspaceDir: "/tmp/agy-workspaces",
		defaultCLIBin:       "/opt/agy/agy",
		newBackend:          newAgyBackend,
	},
	"claude": {
		defaultHomeDir:      "/home/claude",
		defaultWorkspaceDir: "/tmp/claude-workspaces",
		defaultCLIBin:       "/opt/claude/claude",
		newBackend:          newClaudeBackend,
	},
	"codex": {
		defaultHomeDir:      "/home/codex",
		defaultWorkspaceDir: "/tmp/codex-workspaces",
		defaultCLIBin:       "/opt/codex/codex",
		newBackend:          newCodexBackend,
	},
}

type runnerConfig struct {
	token        string
	backendName  string
	homeDir      string
	workspaceDir string
	cliBin       string
	backend      Backend
}

func supportedBackends() []string {
	names := make([]string, 0, len(backendSpecs))
	for name := range backendSpecs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func loadRunnerConfig(getenv func(string) string) (runnerConfig, error) {
	token := getenv("RUNNER_TOKEN")
	if len(token) < 32 {
		return runnerConfig{}, errors.New("RUNNER_TOKEN must contain at least 32 bytes")
	}
	backendName := strings.ToLower(strings.TrimSpace(getenv("RUNNER_BACKEND")))
	if backendName == "" {
		backendName = "agy"
	}
	spec, ok := backendSpecs[backendName]
	if !ok {
		return runnerConfig{}, fmt.Errorf("unsupported RUNNER_BACKEND %q (supported: %s)", backendName, strings.Join(supportedBackends(), ", "))
	}
	homeDir := cmp.Or(strings.TrimSpace(getenv("RUNNER_HOME")), spec.defaultHomeDir)
	workspaceDir := cmp.Or(strings.TrimSpace(getenv("RUNNER_WORKSPACE_DIR")), spec.defaultWorkspaceDir)
	cliBin := cmp.Or(strings.TrimSpace(getenv("RUNNER_CLI_BIN")), spec.defaultCLIBin)

	backend, err := spec.newBackend(backendConfig{
		homeDir: homeDir,
		cliBin:  cliBin,
		getenv:  getenv,
	})
	if err != nil {
		return runnerConfig{}, err
	}
	return runnerConfig{
		token:        token,
		backendName:  backendName,
		homeDir:      homeDir,
		workspaceDir: workspaceDir,
		cliBin:       cliBin,
		backend:      backend,
	}, nil
}

// isolatedEnv constructs a minimal allowlisted environment for CLI subprocesses
// so API keys, bridge tokens, and other pod secrets are never inherited.
func isolatedEnv(homeDir, cliBin string) []string {
	pathDirs := []string{"/usr/local/bin", "/usr/bin", "/bin"}
	if binDir := filepath.Dir(cliBin); binDir != "" && binDir != "." && !slices.Contains(pathDirs, binDir) {
		pathDirs = append([]string{binDir}, pathDirs...)
	}
	return []string{
		"HOME=" + homeDir,
		"PATH=" + strings.Join(pathDirs, ":"),
		"LANG=C.UTF-8",
	}
}

type tailBuffer struct {
	mu        sync.Mutex
	buf       []byte
	pos       int
	full      bool
	truncated bool
}

func newTailBuffer(limit int) *tailBuffer {
	return &tailBuffer{buf: make([]byte, limit)}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	limit := len(b.buf)
	if n == 0 || limit == 0 {
		return n, nil
	}
	if n >= limit {
		if b.full || b.pos > 0 || n > limit {
			b.truncated = true
		}
		copy(b.buf, p[n-limit:])
		b.pos = 0
		b.full = true
		return n, nil
	}
	if b.full || b.pos+n > limit {
		b.truncated = true
	}
	first := min(n, limit-b.pos)
	copy(b.buf[b.pos:], p[:first])
	if first < n {
		copy(b.buf, p[first:])
	}
	b.pos = (b.pos + n) % limit
	if b.pos == 0 || first < n {
		b.full = true
	}
	return n, nil
}

func (b *tailBuffer) Snapshot() (string, bool) {
	if b == nil {
		return "", false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []byte
	if !b.full {
		out = append([]byte(nil), b.buf[:b.pos]...)
	} else {
		out = make([]byte, len(b.buf))
		n := copy(out, b.buf[b.pos:])
		copy(out[n:], b.buf[:b.pos])
	}
	if b.truncated {
		for len(out) > 0 && (out[0]&0xc0) == 0x80 {
			out = out[1:]
		}
	}
	return string(out), b.truncated
}

func logTurnFailure(logf func(string, ...any), backendName, contextKey string, err error, stderr *tailBuffer) {
	if logf == nil {
		return
	}
	reason := err.Error()
	var detailed detailedError
	if errors.As(err, &detailed) {
		if detail := strings.TrimSpace(detailed.LogDetail()); detail != "" {
			reason = detail
		}
	}
	shortContext := contextKey
	if len(shortContext) > 12 {
		shortContext = shortContext[:12]
	}
	tail, truncated := stderr.Snapshot()
	tail = strings.TrimSpace(tail)
	switch {
	case tail == "":
		logf("%s turn failed (context=%s): %s", backendName, shortContext, reason)
	case truncated:
		logf("%s turn failed (context=%s): %s; stderr (truncated): %s", backendName, shortContext, reason, tail)
	default:
		logf("%s turn failed (context=%s): %s; stderr: %s", backendName, shortContext, reason, tail)
	}
}

type runnerService struct {
	backend       Backend
	workspaceRoot string
	logf          func(string, ...any)
}

func (r *runnerService) runTurn(ctx context.Context, request turn) (reply answer, err error) {
	contextKey := contextHash(request.ContextID)
	stderr := newTailBuffer(maxStderrBytes)
	defer func() {
		if err != nil {
			logTurnFailure(r.logf, r.backend.Name(), contextKey, err, stderr)
		}
	}()

	dir := filepath.Join(r.workspaceRoot, contextKey)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return answer{}, err
	}
	reply, err = r.backend.RunTurn(ctx, request, turnRuntime{
		workspaceDir: dir,
		stderr:       stderr,
	})
	if err != nil {
		return answer{}, err
	}
	if reply.SessionID == "" {
		return answer{}, fmt.Errorf("%s returned an empty session ID", r.backend.Name())
	}
	if len(reply.Text) > maxReplyBytes {
		return answer{}, fmt.Errorf("%s reply exceeded the size limit", r.backend.Name())
	}
	return reply, nil
}

func runnerHandler(token string, invoke func(context.Context, turn) (answer, error)) http.Handler {
	inFlight := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/turn", func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		var input turn
		body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 6*maxPromptBytes+2048))
		body.DisallowUnknownFields()
		if err := body.Decode(&input); err != nil || body.Decode(new(any)) != io.EOF ||
			input.ContextID == "" || len(input.ContextID) > 128 || len(input.SessionID) > 128 ||
			strings.TrimSpace(input.Prompt) == "" || len(input.Prompt) > maxPromptBytes {
			http.Error(w, "invalid turn", http.StatusBadRequest)
			return
		}
		select {
		case inFlight <- struct{}{}:
			defer func() { <-inFlight }()
		default:
			http.Error(w, "runner is busy", http.StatusTooManyRequests)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), turnTimeout)
		defer cancel()
		response, err := invoke(ctx, input)
		switch {
		case errors.Is(err, errLoginRequired):
			http.Error(w, "CLI OAuth login required", http.StatusPreconditionRequired)
		case ctx.Err() != nil:
			http.Error(w, "runner turn timed out", http.StatusGatewayTimeout)
		case err != nil:
			http.Error(w, "runner request failed", http.StatusBadGateway)
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(response)
		}
	})
	return mux
}

func serveRunner() error {
	cfg, err := loadRunnerConfig(os.Getenv)
	if err != nil {
		return err
	}
	service := &runnerService{
		backend:       cfg.backend,
		workspaceRoot: cfg.workspaceDir,
		logf:          log.Printf,
	}
	server := http.Server{
		Addr:              ":8080",
		Handler:           runnerHandler(cfg.token, service.runTurn),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      turnTimeout + 5*time.Second,
		IdleTimeout:       30 * time.Second,
	}
	return server.ListenAndServe()
}
