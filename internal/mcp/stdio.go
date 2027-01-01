package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/patrikcze/llmtui/internal/procutil"
	"github.com/patrikcze/llmtui/internal/redact"
	"github.com/patrikcze/llmtui/internal/terminaltext"
)

// protocolVersion is the MCP revision llmtui speaks during initialize.
const protocolVersion = "2024-11-05"

// clientName / clientVersion identify llmtui to servers in the handshake.
const (
	clientName    = "llmtui"
	clientVersion = "0.9.5"
	maxFrameBytes = 4 << 20
)

var ErrFrameTooLarge = errors.New("mcp: JSON-RPC frame exceeds the 4 MiB limit")

// StdioClient speaks MCP (JSON-RPC 2.0 over newline-delimited stdio) to a
// subprocess. Requests and responses are correlated by id via a background
// reader goroutine, so concurrent calls are safe.
type StdioClient struct {
	cfg ServerConfig
	cmd *exec.Cmd
	w   io.WriteCloser
	r   *bufio.Reader

	mu      sync.Mutex
	nextID  int
	pending map[int]chan rpcResponse // calls without an answer yet
	lostErr error                    // why the connection ended, if known

	// writeSlot holds one token while a frame is written. Unlike a mutex,
	// waiting for it can be given up.
	writeSlot chan struct{}
	// answers holds replies to the server's own requests.
	answers chan rpcReply

	closeOnce sync.Once
	closed    chan struct{}
	stderr    lockedBuffer
}

func newStdioClient(cfg ServerConfig) *StdioClient {
	return &StdioClient{
		cfg:       cfg,
		pending:   map[int]chan rpcResponse{},
		writeSlot: make(chan struct{}, 1),
		answers:   make(chan rpcReply, 16),
		closed:    make(chan struct{}),
	}
}

// lockedBuffer keeps the recent stderr of a server. It holds raw text and
// redacts on reading: output arrives in arbitrary pieces, and a credential can
// only be recognized once all of it is here.
type lockedBuffer struct {
	mu      sync.Mutex
	s       string
	stopped bool // no safe place to cut was found; nothing more is kept
}

const (
	// maxServerStderrBytes bounds what is shown.
	maxServerStderrBytes = 4096
	// maxRawServerStderrBytes bounds what is kept. It is much larger, so that
	// dropping the oldest half rarely lands inside a credential.
	maxRawServerStderrBytes = 32 * 1024
)

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	text := terminaltext.Sanitize(string(p))
	// In pieces, so that one huge write is checked like many small ones.
	for len(text) > 0 && !b.stopped {
		piece := text[:min(len(text), maxServerStderrBytes)]
		text = text[len(piece):]
		b.s += piece
		if len(b.s) > maxRawServerStderrBytes {
			b.compact()
		}
	}
	return len(p), nil
}

// compact drops the oldest output. It cuts only at a line start that splits no
// credential, which holds when both sides redact to the same text apart as
// together. What it keeps stays raw. Without such a place, because of an
// overlong line or a private key that does not end, it cannot tell what later
// output belongs to, so it stops keeping any.
func (b *lockedBuffer) compact() {
	from := len(b.s) - maxRawServerStderrBytes/2
	whole := redactStderr(b.s)
	const attempts = 64 // more lines than a private key has
	for range attempts {
		newline := strings.IndexByte(b.s[from:], '\n')
		if newline < 0 || from+newline+1 > len(b.s)-maxServerStderrBytes {
			break
		}
		from += newline + 1
		if redactStderr(b.s[:from])+redactStderr(b.s[from:]) == whole {
			b.s = b.s[from:]
			return
		}
	}
	b.s, b.stopped = "[further output omitted]\n", true
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	shown := redactStderr(b.s)
	if tail, cut := terminaltext.TailBytes(shown, maxServerStderrBytes); cut {
		return tail
	}
	return shown
}

func redactStderr(s string) string {
	return stderrSecretPattern.ReplaceAllString(redact.Secrets(s), `${1}[REDACTED]`)
}

// StdioFactory returns a ClientFactory that builds stdio MCP clients. It is
// the transport a registry uses to actually connect to servers.
func StdioFactory() ClientFactory {
	return func(c ServerConfig) (Client, error) {
		if c.Transport != TransportStdio {
			return nil, fmt.Errorf("mcp: unsupported transport %q (only %q)", c.Transport, TransportStdio)
		}
		if c.Command == "" {
			return nil, fmt.Errorf("mcp: server %q has no command", c.Name)
		}
		return newStdioClient(c), nil
	}
}

// --- JSON-RPC framing --------------------------------------------------------

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int   `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int            `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

// rpcReply answers a request the server sent. Its id is the server's own and
// goes back as it came; both sides number their requests independently.
type rpcReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

const rpcMethodNotFound = -32601

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("mcp error %d: %s", e.Code, e.Message) }

// --- lifecycle ---------------------------------------------------------------

// Connect starts the subprocess, begins reading, and performs the MCP
// initialize handshake. Starting the process runs the configured command.
func (c *StdioClient) Connect(ctx context.Context) error {
	if c.cmd == nil && c.w == nil { // real process (tests inject w/r directly)
		cmd := exec.Command(c.cfg.Command, c.cfg.Args...)
		env, err := serverEnv(c.cfg.Env)
		if err != nil {
			return fmt.Errorf("mcp: resolve environment: %w", err)
		}
		cmd.Env = env
		procutil.SetupProcAttr(cmd)
		// A descendant that leaves the process group (setsid) survives the
		// group kill and can hold the inherited stderr pipe open forever;
		// without this bound cmd.Wait — and therefore Close — never returns.
		cmd.WaitDelay = 3 * time.Second
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return fmt.Errorf("mcp: stdin pipe: %w", err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return fmt.Errorf("mcp: stdout pipe: %w", err)
		}
		// MCP data travels on stdout. Capture stderr for bounded, redacted startup
		// diagnostics instead of discarding the cause when a child exits early.
		cmd.Stderr = &c.stderr
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("mcp: start %q: %w", c.cfg.Command, err)
		}
		if err := procutil.TrackProcess(cmd); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return fmt.Errorf("mcp: contain %q process tree: %w", c.cfg.Command, err)
		}
		c.cmd = cmd
		c.w = stdin
		c.r = bufio.NewReader(stdout)
	}
	go c.readLoop()

	if err := c.handshake(ctx); err != nil {
		_ = c.Close()
		return c.withServerStderr(err)
	}
	return nil
}

// stderrSecretPattern is broader than redact.Secrets: server diagnostics have
// no reader that needs the value of any key that merely mentions a credential.
var stderrSecretPattern = regexp.MustCompile(`(?i)((?:token|secret|password|authorization|api[_-]?key)[^=:\s]*\s*[=:]\s*)\S+`)

func (c *StdioClient) withServerStderr(err error) error {
	msg := strings.TrimSpace(c.stderr.String())
	if msg == "" {
		return err
	}
	return fmt.Errorf("%w; server stderr: %s", err, msg)
}

// handshake performs initialize + notifications/initialized.
func (c *StdioClient) handshake(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": clientName, "version": clientVersion},
	}
	if _, err := c.call(ctx, "initialize", params); err != nil {
		return fmt.Errorf("mcp: initialize: %w", err)
	}
	if err := c.notify(ctx, "notifications/initialized", nil); err != nil {
		return fmt.Errorf("mcp: initialized notification: %w", err)
	}
	return nil
}

// Limits on one server's catalog. Far above real servers, they stop one that
// never ends it.
const (
	maxCatalogPages = 100
	maxCatalogTools = 2000
	maxCatalogBytes = 16 << 20
)

// ListTools reads the whole catalog, following tools/list from page to page.
// It returns all tools or an error, never a part of them.
func (c *StdioClient) ListTools(ctx context.Context) ([]Tool, error) {
	var (
		out    []Tool
		cursor string
		size   int
	)
	byName := map[string]Tool{}
	seen := map[string]bool{}
	for range maxCatalogPages {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		if size += len(raw); size > maxCatalogBytes {
			return nil, fmt.Errorf("mcp: tools/list is larger than %d MiB", maxCatalogBytes>>20)
		}
		page, next, err := c.decodeToolPage(raw)
		if err != nil {
			return nil, err
		}
		for _, tool := range page {
			known, dup := byName[tool.Name]
			if !dup {
				byName[tool.Name] = tool
				out = append(out, tool)
				continue
			}
			if known.Description != tool.Description || !bytes.Equal(known.Schema, tool.Schema) {
				return nil, fmt.Errorf("mcp: tools/list has two different tools named %q", tool.Name)
			}
		}
		if len(out) > maxCatalogTools {
			return nil, fmt.Errorf("mcp: tools/list has more than %d tools", maxCatalogTools)
		}
		if next == "" {
			return out, nil
		}
		if seen[next] {
			return nil, fmt.Errorf("mcp: tools/list repeats a page")
		}
		seen[next] = true
		cursor = next
	}
	return nil, fmt.Errorf("mcp: tools/list has more than %d pages", maxCatalogPages)
}

func (c *StdioClient) decodeToolPage(raw json.RawMessage) (tools []Tool, nextCursor string, err error) {
	var payload struct {
		NextCursor string `json:"nextCursor"`
		Tools      []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, "", fmt.Errorf("mcp: decode tools/list: %w", err)
	}
	out := make([]Tool, 0, len(payload.Tools))
	for _, t := range payload.Tools {
		name := terminaltext.Sanitize(t.Name)
		if name == "" {
			return nil, "", fmt.Errorf("mcp: tools/list returned a tool without a printable name")
		}
		out = append(out, Tool{
			Server:      c.cfg.Name,
			Name:        name,
			Description: terminaltext.Sanitize(t.Description),
			Schema:      t.InputSchema,
		})
	}
	return out, payload.NextCursor, nil
}

// CallTool issues tools/call and flattens text content into a Result.
func (c *StdioClient) CallTool(ctx context.Context, name string, input json.RawMessage) (Result, error) {
	args := input
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	params := map[string]any{"name": name, "arguments": args}
	raw, err := c.call(ctx, "tools/call", params)
	if err != nil {
		return Result{}, err
	}
	var payload struct {
		Content []struct {
			Type string          `json:"type"`
			Text string          `json:"text"`
			Data json.RawMessage `json:"data"`
		} `json:"content"`
		IsError    bool            `json:"isError"`
		Structured json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return Result{}, fmt.Errorf("mcp: decode tools/call: %w", err)
	}
	var b strings.Builder
	parts := make([]ContentPart, 0, len(payload.Content))
	for _, part := range payload.Content {
		if part.Type == "text" {
			b.WriteString(part.Text)
		}
		bytes := len(part.Text)
		if bytes == 0 {
			bytes = len(part.Data)
		}
		parts = append(parts, ContentPart{Type: part.Type, Bytes: bytes, Supported: part.Type == "text"})
	}
	return Result{Content: b.String(), IsError: payload.IsError, Parts: parts, Structured: append(json.RawMessage(nil), payload.Structured...)}, nil
}

// Close closes stdin, then terminates the process (and, on Unix, its process
// group, so wrapper commands like npx/uvx/sh -c don't leave grandchildren
// running), and unblocks callers.
func (c *StdioClient) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)
		stdinClosed := make(chan struct{})
		go func() {
			defer close(stdinClosed)
			if c.w != nil {
				_ = c.w.Close()
			}
		}()
		if c.cmd != nil && c.cmd.Process != nil {
			procutil.Terminate(c.cmd)
		}
		// On some systems closing a pipe waits for the write blocked in it,
		// which the end of the process releases.
		select {
		case <-stdinClosed:
		case <-time.After(3 * time.Second):
		}
	})
	return nil
}

// Retired reports whether the connection is gone. It never comes back; a new
// client is needed.
func (c *StdioClient) Retired() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// retire ends a connection that cannot be used any more. Callers waiting for
// an answer get cause. The process is torn down in the background.
func (c *StdioClient) retire(cause error) {
	c.mu.Lock()
	if c.lostErr == nil {
		c.lostErr = cause
	}
	c.mu.Unlock()
	go func() { _ = c.Close() }()
	<-c.closed
}

func (c *StdioClient) closedErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lostErr != nil {
		return c.lostErr
	}
	return fmt.Errorf("mcp: connection closed")
}

// --- request/response plumbing ----------------------------------------------

// call sends a request and waits for the correlated response, the context, or
// connection close.
func (c *StdioClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan rpcResponse, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	if err := c.write(ctx, rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params}); err != nil {
		return nil, err
	}

	var ended error
	select {
	case <-ctx.Done():
		ended = ctx.Err()
	case <-c.closed:
		ended = c.closedErr()
	case resp := <-ch:
		return resp.outcome()
	}
	// An answer that is already here counts, whatever else happened.
	select {
	case resp := <-ch:
		return resp.outcome()
	default:
		return nil, ended
	}
}

func (r rpcResponse) outcome() (json.RawMessage, error) {
	if r.Error != nil {
		return nil, r.Error
	}
	if r.Result == nil {
		return nil, fmt.Errorf("mcp: the reply has neither a result nor an error")
	}
	return r.Result, nil
}

// notify sends a request with no id (a JSON-RPC notification).
func (c *StdioClient) notify(ctx context.Context, method string, params any) error {
	return c.write(ctx, rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
}

// writeGrace is how long a frame may take to finish after its caller gave up.
// A server that reads needs a moment at most, and is not to blame for the
// cancellation.
const writeGrace = time.Second

// write sends one message as a single newline-delimited line. A message that
// is cancelled before its turn is not sent. Once a frame is on its way it
// cannot be taken back, so giving up on it ends the connection: the server
// would take whatever follows for the rest of that frame.
func (c *StdioClient) write(ctx context.Context, msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	select {
	case c.writeSlot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		return c.closedErr()
	}
	// Cancellation can happen while encoding or waiting behind another write.
	if err := ctx.Err(); err != nil {
		<-c.writeSlot
		return err
	}
	// Closing ends the write in front, so the turn can come together with the
	// close. Nothing may be sent then: its caller is told the call failed.
	if c.Retired() {
		<-c.writeSlot
		return c.closedErr()
	}
	written := make(chan error, 1)
	go func() {
		_, err := c.w.Write(append(data, '\n'))
		<-c.writeSlot
		written <- err
	}()
	select {
	case err = <-written:
	case <-c.closed:
		return c.closedErr()
	case <-ctx.Done():
		select {
		case err = <-written: // sent; the caller still sees its context end
		case <-time.After(writeGrace):
			c.retire(fmt.Errorf("mcp: the server stopped reading; the connection was closed"))
			return fmt.Errorf("mcp: the server stopped reading, so the connection was closed: %w", ctx.Err())
		}
	}
	if err != nil {
		err = fmt.Errorf("mcp: write: %w", err)
		c.retire(err)
	}
	return err
}

// readLoop reads newline-delimited frames until the connection ends. Nothing
// it does with a frame waits for anyone.
func (c *StdioClient) readLoop() {
	go c.answerLoop()
	for {
		line, err := readBoundedLine(c.r, maxFrameBytes)
		if len(line) > 0 {
			c.dispatch(line)
		}
		if err != nil {
			cause := fmt.Errorf("mcp: connection closed")
			if err != io.EOF {
				cause = fmt.Errorf("mcp: read: %w", err)
			}
			c.retire(cause)
			return
		}
	}
}

// dispatch tells a frame's kind by its members, not by its id: a server's own
// request may carry the same number as one of ours.
func (c *StdioClient) dispatch(line []byte) {
	var frame struct {
		ID     json.RawMessage `json:"id"`
		Method *string         `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if json.Unmarshal(line, &frame) != nil || len(frame.ID) == 0 || string(frame.ID) == "null" {
		return // not JSON-RPC, or a notification; none of them is used
	}
	if frame.Method != nil {
		reply := rpcReply{JSONRPC: "2.0", ID: frame.ID}
		if *frame.Method == "ping" {
			reply.Result = struct{}{}
		} else {
			reply.Error = &rpcError{Code: rpcMethodNotFound, Message: "method not supported by this client"}
		}
		select {
		case c.answers <- reply:
		default: // the server asks faster than it reads
		}
		return
	}
	var id int
	if json.Unmarshal(frame.ID, &id) != nil {
		return
	}
	// Taking the call out makes this its only answer; duplicates and answers
	// that come too late find nothing.
	c.mu.Lock()
	ch, waiting := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if waiting {
		ch <- rpcResponse{Result: frame.Result, Error: frame.Error} // has room for one
	}
}

// answerTimeout bounds sending one answer to the server.
const answerTimeout = 30 * time.Second

func (c *StdioClient) answerLoop() {
	for {
		select {
		case <-c.closed:
			return
		case reply := <-c.answers:
			ctx, cancel := context.WithTimeout(context.Background(), answerTimeout)
			_ = c.write(ctx, reply) // a failure ends the connection by itself
			cancel()
		}
	}
}

// readBoundedLine reads one newline-delimited JSON-RPC frame while capping
// allocation even when a compromised server never sends a newline. ReadSlice
// exposes the reader's bounded internal fragments; we stop as soon as their
// aggregate crosses the protocol limit instead of buffering to EOF.
func readBoundedLine(r *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		fragment, err := r.ReadSlice('\n')
		if len(line)+len(fragment) > max {
			return nil, ErrFrameTooLarge
		}
		line = append(line, fragment...)
		switch err {
		case nil:
			return line, nil
		case bufio.ErrBufferFull:
			continue
		default:
			return line, err
		}
	}
}

// serverEnv builds the subprocess environment: a small safe base plus the
// user-configured overrides. The full host environment is not inherited, so
// unrelated host secrets do not leak into the server.
func serverEnv(overrides map[string]string) ([]string, error) {
	base := map[string]string{}
	for _, key := range []string{"PATH", "HOME", "USER", "SHELL", "LANG", "LC_ALL", "TMPDIR", "TERM"} {
		if v, ok := os.LookupEnv(key); ok {
			base[key] = v
		}
	}
	for k, ref := range overrides {
		v, err := resolveEnvValue(ref)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		// Viper normalizes map keys to lowercase while unmarshalling. For the
		// common pass-through form FOO: env:FOO, recover the exact (and on Unix,
		// case-sensitive) destination name from the reference.
		destination := k
		if name, ok := strings.CutPrefix(ref, "env:"); ok && strings.EqualFold(k, name) {
			destination = name
		}
		base[destination] = v
	}
	out := make([]string, 0, len(base))
	for k, v := range base {
		out = append(out, k+"="+v)
	}
	return out, nil
}

// resolveEnvValue lets MCP configuration refer to a secret without storing it
// in llmtui's YAML. Plain values remain supported for backwards compatibility.
func resolveEnvValue(ref string) (string, error) {
	if name, ok := strings.CutPrefix(ref, "env:"); ok {
		if name == "" {
			return "", fmt.Errorf("empty env reference")
		}
		v, ok := os.LookupEnv(name)
		if !ok || v == "" {
			return "", fmt.Errorf("environment variable %q is not set", name)
		}
		return v, nil
	}
	if path, ok := strings.CutPrefix(ref, "file:"); ok {
		if path == "" {
			return "", fmt.Errorf("empty file reference")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read secret file: %w", err)
		}
		v := strings.TrimRight(string(b), "\r\n")
		if v == "" {
			return "", fmt.Errorf("secret file is empty")
		}
		return v, nil
	}
	return ref, nil
}
