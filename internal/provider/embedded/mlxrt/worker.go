package mlxrt

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// MinProtocolVersion and ProtocolVersion bound the worker stdio protocol
// versions this client supports. Protocol 3 adds isolated request evaluation,
// clear_cache, and explicit Metal/device/variant reporting in ready.
const (
	MinProtocolVersion = 2
	ProtocolVersion    = 3
)

// Bounds on worker lifecycle steps. Variables so tests can shorten them.
var (
	readyTimeout      = 3 * time.Minute
	cancelTimeout     = 30 * time.Second
	shutdownTimeout   = 10 * time.Second
	clearCacheTimeout = 5 * time.Second
)

// wireEvent is one line the worker writes to stdout.
type wireEvent struct {
	Event              string          `json:"event"`
	ID                 string          `json:"id"`
	Kind               string          `json:"kind"`
	Text               string          `json:"text"`
	Call               json.RawMessage `json:"call"`
	PromptTokens       int             `json:"prompt_tokens"`
	CachedPromptTokens *int            `json:"cached_prompt_tokens"`
	CompletionTokens   int             `json:"completion_tokens"`
	CompletionEstimate bool            `json:"completion_estimated"`
	UsageKnown         bool            `json:"usage_known"`
	DoneReason         string          `json:"done_reason"`
	Code               string          `json:"code"`
	Message            string          `json:"message"`
	Memory             *wireMemory     `json:"memory"`

	// ready
	Protocol       int    `json:"protocol"`
	Model          string `json:"model"`
	ManifestDigest string `json:"manifest_digest"`
	Renderer       string `json:"renderer"`
	Parser         string `json:"parser"`
	ContextLength  int    `json:"context_length"`
	MLXVersion     string `json:"mlx_version"`
	Ollama         string `json:"ollama"`
	Variant        string `json:"variant"`
	PatchSHA256    string `json:"patch_sha256"`
	GPU            bool   `json:"gpu"`
	Metal          bool   `json:"metal"`
	Device         string `json:"device"`
	LoadMillis     int64  `json:"load_ms"`

	// imported
	Normalized      []string `json:"normalized"`
	ToolSupport     bool     `json:"tool_support"`
	ThinkingSupport bool     `json:"thinking_support"`
}

// workerCommand builds the worker command. Tests replace it with a fake.
var workerCommand = func(runtimeDir string, args ...string) *exec.Cmd {
	return exec.Command(filepath.Join(runtimeDir, WorkerName), args...)
}

// process is one running worker.
type process struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	events  chan wireEvent
	exited  chan struct{}
	waitErr error
	stderr  *boundedTail
	writeMu sync.Mutex
}

func startWorker(runtimeDir, store string, args ...string) (*process, error) {
	cmd := workerCommand(runtimeDir, args...)
	cmd.Dir = runtimeDir
	// A scrubbed environment: no API keys, no DYLD_* or OLLAMA_* overrides
	// from the user's shell reach the native code. Anything the command
	// builder set itself (only test fakes do) is kept.
	home, _ := os.UserHomeDir()
	cmd.Env = append([]string{"HOME=" + home, "PATH=/usr/bin:/bin", "OLLAMA_MODELS=" + store}, cmd.Env...)
	p := &process{cmd: cmd, events: make(chan wireEvent, 256), exited: make(chan struct{}), stderr: &boundedTail{max: 16 << 10}}
	cmd.Stderr = p.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start MLX worker: %w", err)
	}
	p.stdin = stdin
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 64<<20)
		for sc.Scan() {
			var e wireEvent
			if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
				e = wireEvent{Event: "protocol_error", Message: "unreadable worker output"}
			}
			p.events <- e
		}
		close(p.events)
		p.waitErr = cmd.Wait()
		close(p.exited)
	}()
	return p, nil
}

func (p *process) send(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err = p.stdin.Write(append(data, '\n'))
	return err
}

func (p *process) alive() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

// exitError describes an unexpected worker exit with its diagnostics.
func (p *process) exitError() error {
	<-p.exited
	msg := "MLX worker exited unexpectedly"
	if p.waitErr != nil {
		msg += " (" + p.waitErr.Error() + ")"
	}
	if tail := p.stderr.String(); tail != "" {
		msg += ": " + lastLines(tail, 6)
	}
	return errors.New(qualifyTerminationError(msg))
}

// stop closes stdin, the worker's stop signal, and waits a bounded time
// before killing it.
func (p *process) stop() {
	_ = p.stdin.Close()
	select {
	case <-p.exited:
	case <-time.After(shutdownTimeout):
		_ = p.cmd.Process.Kill()
		<-p.exited
	}
}

func (p *process) kill() {
	_ = p.cmd.Process.Kill()
	_ = p.stdin.Close()
	<-p.exited
}

// boundedTail keeps the last max bytes written to it.
type boundedTail struct {
	mu   sync.Mutex
	max  int
	data []byte
}

func (b *boundedTail) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if len(b.data) > b.max {
		b.data = append([]byte(nil), b.data[len(b.data)-b.max:]...)
	}
	return len(p), nil
}

func (b *boundedTail) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}

func lastLines(s string, n int) string {
	lines := splitLines(s)
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := ""
	for i, l := range lines {
		if i > 0 {
			out += " | "
		}
		out += l
	}
	return out
}

func splitLines(s string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			if i > start {
				lines = append(lines, s[start:i])
			}
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

// waitEvent returns the next worker event or an error when the context ends
// or the worker exits.
func (p *process) waitEvent(ctx context.Context) (wireEvent, error) {
	select {
	case e, ok := <-p.events:
		if !ok {
			return wireEvent{}, p.exitError()
		}
		return e, nil
	case <-ctx.Done():
		return wireEvent{}, ctx.Err()
	}
}
