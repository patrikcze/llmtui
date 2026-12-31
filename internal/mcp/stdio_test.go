package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// fakeServer plays a minimal MCP server over the given reader/writer: it
// answers initialize, tools/list, and tools/call, and ignores notifications.
func fakeServer(t *testing.T, in io.Reader, out io.Writer) {
	t.Helper()
	r := bufio.NewReader(in)
	respond := func(id *int, result any) {
		res, _ := json.Marshal(result)
		msg, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: id, Result: res})
		_, _ = out.Write(append(msg, '\n'))
	}
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var req rpcRequest
			if json.Unmarshal(line, &req) == nil {
				switch req.Method {
				case "initialize":
					params, _ := req.Params.(map[string]any)
					clientInfo, _ := params["clientInfo"].(map[string]any)
					if got, _ := clientInfo["name"].(string); got != clientName {
						t.Errorf("initialize clientInfo.name = %q, want %q", got, clientName)
					}
					if got, _ := clientInfo["version"].(string); got != clientVersion {
						t.Errorf("initialize clientInfo.version = %q, want %q", got, clientVersion)
					}
					respond(req.ID, map[string]any{
						"protocolVersion": protocolVersion,
						"serverInfo":      map[string]any{"name": "fake", "version": "1"},
						"capabilities":    map[string]any{},
					})
				case "notifications/initialized":
					// no response for notifications
				case "tools/list":
					respond(req.ID, map[string]any{"tools": []map[string]any{
						{"name": "echo", "description": "echo text", "inputSchema": map[string]any{"type": "object"}},
					}})
				case "tools/call":
					respond(req.ID, map[string]any{
						"content": []map[string]any{{"type": "text", "text": "echoed!"}},
						"isError": false,
					})
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// newPipedClient wires a StdioClient to an in-process fake server, bypassing
// subprocess creation.
func newPipedClient(t *testing.T) *StdioClient {
	t.Helper()
	c2sR, c2sW, _ := os.Pipe() // client -> server
	s2cR, s2cW, _ := os.Pipe() // server -> client
	go fakeServer(t, c2sR, s2cW)
	return &StdioClient{
		cfg:       ServerConfig{Name: "fake", Transport: TransportStdio, Command: "fake"},
		pending:   map[int]chan rpcResponse{},
		closed:    make(chan struct{}),
		writeSlot: make(chan struct{}, 1),
		answers:   make(chan rpcReply, 1),
		w:         c2sW,
		r:         bufio.NewReader(s2cR),
	}
}

func TestStdioHandshakeListAndCall(t *testing.T) {
	c := newPipedClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	tools, err := c.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("tools = %+v", tools)
	}
	if tools[0].Server != "fake" {
		t.Errorf("tool server = %q, want fake", tools[0].Server)
	}

	res, err := c.CallTool(ctx, "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.Content != "echoed!" || res.IsError {
		t.Errorf("result = %+v", res)
	}
}

func TestStdioClientVersion(t *testing.T) {
	if clientVersion != "0.9.5" {
		t.Errorf("clientVersion = %q, want release version 0.9.5", clientVersion)
	}
}

func TestStdioCallAfterCloseFails(t *testing.T) {
	c := newPipedClient(t)
	ctx := context.Background()
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.ListTools(ctx); err == nil {
		t.Error("ListTools succeeded after Close")
	}
}

type cancellationAdmissionWriter struct {
	writes int
}

func (w *cancellationAdmissionWriter) Write(p []byte) (int, error) {
	w.writes++
	return len(p), nil
}

func (*cancellationAdmissionWriter) Close() error { return nil }

func TestStdioCancelledCallNeverTransmits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := &cancellationAdmissionWriter{}
	c := &StdioClient{w: w, pending: map[int]chan rpcResponse{}, closed: make(chan struct{}), writeSlot: make(chan struct{}, 1), answers: make(chan rpcReply, 1)}
	_, err := c.CallTool(ctx, "mutation", json.RawMessage(`{}`))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CallTool error = %v, want context.Canceled", err)
	}
	if w.writes != 0 || len(c.pending) != 0 || c.nextID != 0 {
		t.Fatalf("cancelled call admitted: writes=%d pending=%d nextID=%d", w.writes, len(c.pending), c.nextID)
	}
}

type cancellingRPCParams struct {
	cancel context.CancelFunc
}

func (p cancellingRPCParams) MarshalJSON() ([]byte, error) {
	p.cancel()
	return []byte(`{}`), nil
}

func TestStdioCancellationDuringEncodingNeverTransmits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &cancellationAdmissionWriter{}
	c := &StdioClient{w: w, pending: map[int]chan rpcResponse{}, closed: make(chan struct{}), writeSlot: make(chan struct{}, 1), answers: make(chan rpcReply, 1)}
	_, err := c.call(ctx, "tools/call", cancellingRPCParams{cancel: cancel})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("call error = %v, want context.Canceled", err)
	}
	if w.writes != 0 || len(c.pending) != 0 {
		t.Fatalf("cancelled encoded call transmitted: writes=%d pending=%d", w.writes, len(c.pending))
	}
}

func TestStdioFactoryRejectsNonStdio(t *testing.T) {
	f := StdioFactory()
	if _, err := f(ServerConfig{Name: "x", Transport: "http", Command: "srv"}); err == nil {
		t.Error("factory accepted a non-stdio transport")
	}
	if _, err := f(ServerConfig{Name: "x", Transport: TransportStdio, Command: ""}); err == nil {
		t.Error("factory accepted an empty command")
	}
}

func TestServerEnvIsMinimalPlusOverrides(t *testing.T) {
	t.Setenv("PATH", "/usr/bin")
	env, err := serverEnv(map[string]string{"MY_TOKEN": "abc"})
	if err != nil {
		t.Fatalf("serverEnv: %v", err)
	}
	var hasPath, hasToken bool
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			hasPath = true
		}
		if kv == "MY_TOKEN=abc" {
			hasToken = true
		}
	}
	if !hasPath {
		t.Error("serverEnv dropped PATH")
	}
	if !hasToken {
		t.Error("serverEnv dropped the configured override")
	}
}

func TestServerEnvResolvesSecretReferences(t *testing.T) {
	t.Setenv("JIRA_PERSONAL_TOKEN", "from-env")
	secretFile := t.TempDir() + "/token"
	if err := os.WriteFile(secretFile, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env, err := serverEnv(map[string]string{
		"ENV_TOKEN":  "env:JIRA_PERSONAL_TOKEN",
		"FILE_TOKEN": "file:" + secretFile,
	})
	if err != nil {
		t.Fatalf("serverEnv: %v", err)
	}
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, want := range []string{"\nENV_TOKEN=from-env\n", "\nFILE_TOKEN=from-file\n"} {
		if !strings.Contains(joined, want) {
			t.Errorf("serverEnv missing resolved value for %q", want)
		}
	}
}

func TestServerEnvRestoresCaseForViperNormalizedPassThrough(t *testing.T) {
	t.Setenv("JIRA_PERSONAL_TOKEN", "secret")
	env, err := serverEnv(map[string]string{
		"jira_personal_token": "env:JIRA_PERSONAL_TOKEN",
	})
	if err != nil {
		t.Fatalf("serverEnv: %v", err)
	}
	joined := "\n" + strings.Join(env, "\n") + "\n"
	if !strings.Contains(joined, "\nJIRA_PERSONAL_TOKEN=secret\n") {
		t.Fatalf("serverEnv did not restore case-sensitive destination name")
	}
	if strings.Contains(joined, "\njira_personal_token=") {
		t.Fatalf("serverEnv retained Viper-normalized environment name")
	}
}

func TestServerEnvRejectsMissingSecretReference(t *testing.T) {
	if _, err := serverEnv(map[string]string{"TOKEN": "env:LLMTUI_TEST_DEFINITELY_MISSING"}); err == nil {
		t.Fatal("serverEnv accepted an unset secret reference")
	}
}

func TestServerStderrIsBoundedAndRedacted(t *testing.T) {
	c := &StdioClient{}
	_, _ = c.stderr.Write([]byte(strings.Repeat("x", 5000) + "\nstartup failed token=supersecret"))
	if raw := c.stderr.String(); strings.Contains(raw, "supersecret") || len(raw) > maxServerStderrBytes {
		t.Fatalf("stderr buffer was not continuously bounded/redacted: %q", raw)
	}

	err := c.withServerStderr(context.DeadlineExceeded)
	msg := err.Error()
	if strings.Contains(msg, "supersecret") {
		t.Fatal("server stderr leaked a secret")
	}
	if len(msg) > 4200 {
		t.Fatalf("server stderr error was not bounded: %d bytes", len(msg))
	}
}

func TestServerStderrRedactsCredentialsAcrossWrites(t *testing.T) {
	c := &StdioClient{}
	for _, chunk := range []string{"Authorization: Basic ", "c3ludGhldGlj", "\npassword_file=syn", "thetic\nready\n"} {
		_, _ = c.stderr.Write([]byte(chunk))
	}
	got := c.stderr.String()
	if strings.Contains(got, "c3ludGhldGlj") || strings.Contains(got, "thetic") || !strings.Contains(got, "ready") {
		t.Fatal("a credential split across writes was not redacted")
	}
}

// Output arrives in arbitrary pieces, so at any size limit the buffer may be
// holding only the first part of a credential.
func TestServerStderrLimitInsideACredential(t *testing.T) {
	secret := strings.Repeat("a1B2", 9)
	chatter := strings.Repeat("server is running normally\n", 150)
	for name, tc := range map[string]struct{ before, after string }{
		"private key":          {"-----BEGIN PRIVATE KEY-----\nAAAA\n", secret + "\n-----END PRIVATE KEY-----\n"},
		"authorization scheme": {"Authorization: Basic ", secret + "\n"},
		"value on next line":   {"password=\n", secret + "\n"},
		"quoted value":         {`password="first `, secret + "\"\n"},
	} {
		t.Run(name, func(t *testing.T) {
			var buffer lockedBuffer
			for i := 0; i < 40; i += 4 {
				_, _ = buffer.Write([]byte(chatter))
				_, _ = buffer.Write([]byte(strings.Repeat("x", i*100) + "\n" + tc.before))
				_, _ = buffer.Write([]byte(tc.after))
				if strings.Contains(buffer.String(), secret) {
					t.Fatalf("a credential was shown after round %d", i)
				}
			}
			_, _ = buffer.Write([]byte("last words\n"))
			if !strings.HasSuffix(buffer.String(), "last words\n") {
				t.Error("the newest output is missing")
			}
		})
	}
}

func TestServerStderrStopsWhereNoSafeCutExists(t *testing.T) {
	secret := strings.Repeat("a1B2", 9)
	long := strings.Repeat("y", 3*maxRawServerStderrBytes)
	for name, start := range map[string]string{
		"overlong value":               "password=" + long,
		"key opened on a long line":    long + "-----BEGIN PRIVATE KEY-----\n",
		"quote opened on a long line":  long + ` password="part` + "\n",
		"name at the end of long line": long + " password=\n",
		"private key without an end":   "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat(secret+"\n", 3000),
	} {
		t.Run(name, func(t *testing.T) {
			var buffer lockedBuffer
			_, _ = buffer.Write([]byte(start))
			_, _ = buffer.Write([]byte(secret + "\n"))
			if got := buffer.String(); strings.Contains(got, secret) || !strings.Contains(got, "omitted") {
				t.Fatal("output that belongs to a dropped credential was shown")
			}
			if len(buffer.s) > maxRawServerStderrBytes {
				t.Fatalf("%d bytes kept", len(buffer.s))
			}
		})
	}
}

func TestServerStderrTruncationDoesNotSeparateKeyFromValue(t *testing.T) {
	secret := strings.Repeat("a1B2", 100)
	for padding := 2*maxServerStderrBytes - 900; padding < 2*maxServerStderrBytes+100; padding += 50 {
		c := &StdioClient{}
		_, _ = c.stderr.Write([]byte("password=" + secret + "\n"))
		for i := 0; i < padding/50; i++ {
			_, _ = c.stderr.Write([]byte(strings.Repeat("x", 49) + "\n"))
		}
		if strings.Contains(c.stderr.String(), "a1B2") {
			t.Fatalf("part of a credential was shown after %d bytes of later output", padding)
		}
	}
}

func TestStdioReadLoopRejectsOversizedUnterminatedFrame(t *testing.T) {
	c := &StdioClient{
		r:         bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", maxFrameBytes+1)), 1024),
		pending:   map[int]chan rpcResponse{},
		closed:    make(chan struct{}),
		writeSlot: make(chan struct{}, 1),
		answers:   make(chan rpcReply, 1),
	}
	go c.readLoop()

	select {
	case <-c.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("read loop did not reject the oversized frame")
	}
	c.mu.Lock()
	err := c.lostErr
	c.mu.Unlock()
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("read error = %v, want ErrFrameTooLarge", err)
	}
}

func TestReadBoundedLineAllowsFrameAtLimit(t *testing.T) {
	payload := strings.Repeat("x", maxFrameBytes-1) + "\n"
	line, err := readBoundedLine(bufio.NewReaderSize(strings.NewReader(payload), 1024), maxFrameBytes)
	if err != nil {
		t.Fatalf("readBoundedLine: %v", err)
	}
	if len(line) != maxFrameBytes {
		t.Fatalf("line bytes = %d, want %d", len(line), maxFrameBytes)
	}
}
