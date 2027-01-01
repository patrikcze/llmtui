package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// scriptedServer answers each client frame with the frames reply returns.
func scriptedServer(t *testing.T, reply func(frame map[string]any) []string) *StdioClient {
	t.Helper()
	toServerR, toServerW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	c := newStdioClient(ServerConfig{Name: "fake", Transport: TransportStdio, Command: "fake"})
	c.w, c.r = toServerW, bufio.NewReader(toClientR)
	done := make(chan struct{})
	go func() {
		defer close(done)
		in := bufio.NewReader(toServerR)
		for {
			line, err := in.ReadBytes('\n')
			if err != nil {
				_ = toClientW.Close()
				return
			}
			var frame map[string]any
			if err := json.Unmarshal(line, &frame); err != nil {
				t.Errorf("client sent %q", line)
			}
			for _, out := range reply(frame) {
				if _, err := io.WriteString(toClientW, out+"\n"); err != nil {
					return
				}
			}
		}
	}()
	go c.readLoop()
	t.Cleanup(func() {
		_ = c.Close()
		_ = toClientR.Close()
		<-done
	})
	return c
}

func deadline(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestServerRequestsAreNotReplies(t *testing.T) {
	var mu sync.Mutex
	var answers []map[string]any
	answered := make(chan struct{}, 8)
	c := scriptedServer(t, func(frame map[string]any) []string {
		if frame["method"] == nil {
			mu.Lock()
			answers = append(answers, frame)
			mu.Unlock()
			answered <- struct{}{}
			return nil
		}
		id := int(frame["id"].(float64))
		return []string{
			`{"jsonrpc":"2.0","method":"notifications/progress","params":{}}`,
			fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, id),
			`{"jsonrpc":"2.0","id":"abc","method":"sampling/createMessage","params":{}}`,
			fmt.Sprintf(`{"jsonrpc":"2.0","id":%d}`, id+100), // answers nothing
			fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"real"}]}}`, id),
		}
	})
	ctx := deadline(t, 5*time.Second)
	res, err := c.CallTool(ctx, "echo", nil)
	if err != nil || res.Content != "real" {
		t.Fatalf("result %+v, err %v", res, err)
	}
	<-answered
	<-answered
	mu.Lock()
	defer mu.Unlock()
	slices.SortFunc(answers, func(a, b map[string]any) int { return strings.Compare(fmt.Sprint(a["id"]), fmt.Sprint(b["id"])) })
	if len(answers) != 2 || answers[0]["result"] == nil || answers[0]["error"] != nil {
		t.Fatalf("ping was answered with %v", answers)
	}
	if e, _ := answers[1]["error"].(map[string]any); answers[1]["id"] != "abc" || e == nil || e["code"] != float64(-32601) {
		t.Errorf("an unsupported request was answered with %v", answers[1])
	}
}

func TestReplyEnvelopes(t *testing.T) {
	for name, tc := range map[string]struct{ members, want, err string }{
		"null result":       {`"result":null`, "null", ""},
		"null error":        {`"result":{"a":1},"error":null`, `{"a":1}`, ""},
		"error":             {`"error":{"code":5,"message":"nope"}`, "", "nope"},
		"error, null value": {`"result":null,"error":{"code":5,"message":"nope"}`, "", "nope"},
		"neither":           {`"extra":1`, "", "neither"},
	} {
		t.Run(name, func(t *testing.T) {
			c := scriptedServer(t, func(frame map[string]any) []string {
				return []string{fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,%s}`, frame["id"], tc.members)}
			})
			raw, err := c.call(deadline(t, 5*time.Second), "x", nil)
			if string(raw) != tc.want || (err == nil) != (tc.err == "") || (err != nil && !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("result %s, err %v", raw, err)
			}
		})
	}
}

func TestDuplicateAndLateRepliesDoNotBlockTheReader(t *testing.T) {
	var first atomic.Bool
	first.Store(true)
	c := scriptedServer(t, func(frame map[string]any) []string {
		reply := fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":%v}`, frame["id"], frame["id"])
		if first.Swap(false) {
			return []string{reply, reply, reply, reply}
		}
		// Every later answer comes with more copies of the first.
		return []string{`{"jsonrpc":"2.0","id":1,"result":"late"}`, reply, reply}
	})
	ctx := deadline(t, 10*time.Second)
	// Alone, so that request 1 is over before anything answers it again.
	if _, err := c.call(ctx, "x", nil); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if raw, err := c.call(callCtx, "x", nil); err != nil || string(raw) == `"late"` {
				t.Errorf("result %s, err %v", raw, err)
			}
		})
		wg.Go(func() { // cancelled around the time its answer arrives
			callCtx, cancel := context.WithTimeout(ctx, time.Millisecond)
			defer cancel()
			if _, err := c.call(callCtx, "x", nil); err != nil && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("err %v", err)
			}
		})
	}
	wg.Wait()
}

func TestCatalogPages(t *testing.T) {
	tool := func(name, description string) string {
		return fmt.Sprintf(`{"name":%q,"description":%q,"inputSchema":{"type":"object"}}`, name, description)
	}
	page := func(next string, tools ...string) string {
		out := `{"tools":[` + strings.Join(tools, ",") + `]`
		if next != "" {
			out += `,"nextCursor":` + next
		}
		return out + `}`
	}
	endless := func(cursor string) string { return page(`"`+cursor+`x"`, tool("t"+cursor, "")) }
	var crowd []string
	for i := range maxCatalogTools + 1 {
		crowd = append(crowd, tool(fmt.Sprintf("t%d", i), ""))
	}
	for name, tc := range map[string]struct {
		pages map[string]string
		reply func(string) string
		want  []string
		err   string
	}{
		"one page":            {pages: map[string]string{"": page("", tool("a", ""))}, want: []string{"a"}},
		"second page":         {pages: map[string]string{"": page(`"p2"`, tool("a", "")), "p2": page("", tool("b", ""))}, want: []string{"a", "b"}},
		"empty middle page":   {pages: map[string]string{"": page(`"p2"`, tool("a", "")), "p2": page(`"p3"`), "p3": page("", tool("c", ""))}, want: []string{"a", "c"}},
		"null cursor":         {pages: map[string]string{"": page("null", tool("a", ""))}, want: []string{"a"}},
		"same tool twice":     {pages: map[string]string{"": page(`"p2"`, tool("a", "x")), "p2": page("", tool("a", "x"), tool("b", ""))}, want: []string{"a", "b"}},
		"two tools, one name": {pages: map[string]string{"": page(`"p2"`, tool("a", "x")), "p2": page("", tool("a", "y"))}, err: "two different tools"},
		"loop":                {pages: map[string]string{"": page(`"p2"`), "p2": page(`"p2"`)}, err: "repeats"},
		"malformed cursor":    {pages: map[string]string{"": page("7", tool("a", ""))}, err: "decode"},
		"malformed page":      {pages: map[string]string{"": page(`"p2"`, tool("a", "")), "p2": `[]`}, err: "decode"},
		"never ends":          {reply: endless, err: "pages"},
		"too many tools":      {pages: map[string]string{"": page("", crowd...)}, err: "tools"},
	} {
		t.Run(name, func(t *testing.T) {
			c := scriptedServer(t, func(frame map[string]any) []string {
				params, _ := frame["params"].(map[string]any)
				cursor, _ := params["cursor"].(string)
				result := tc.pages[cursor]
				if tc.reply != nil {
					result = tc.reply(cursor)
				}
				return []string{fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":%s}`, frame["id"], result)}
			})
			tools, err := c.ListTools(deadline(t, 10*time.Second))
			var names []string
			for _, tool := range tools {
				names = append(names, tool.Name)
			}
			if !slices.Equal(names, tc.want) || (err == nil) != (tc.err == "") || (err != nil && !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("tools %v, err %v", names, err)
			}
		})
	}
	t.Run("cancelled between pages", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := scriptedServer(t, func(frame map[string]any) []string {
			if params, _ := frame["params"].(map[string]any); params["cursor"] != nil {
				cancel()
				return nil
			}
			return []string{fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":%s}`, frame["id"], page(`"p2"`, tool("a", "")))}
		})
		if tools, err := c.ListTools(ctx); tools != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("tools %v, err %v", tools, err)
		}
	})
}

// stuckPeer never reads. Writes end only when the pipe is closed.
type stuckPeer struct {
	started chan struct{}
	closed  chan struct{}
	once    sync.Once
	writes  atomic.Int32
}

func (s *stuckPeer) Write([]byte) (int, error) {
	if s.writes.Add(1) == 1 {
		close(s.started)
	}
	<-s.closed
	return 0, io.ErrClosedPipe
}

func (s *stuckPeer) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

func TestBlockedWriteRetiresTheConnection(t *testing.T) {
	for name, stop := range map[string]func(c *StdioClient, cancel func()){
		"cancelled": func(_ *StdioClient, cancel func()) { cancel() },
		"closed":    func(c *StdioClient, _ func()) { go func() { _ = c.Close() }(); _ = c.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			peer := &stuckPeer{started: make(chan struct{}), closed: make(chan struct{})}
			silentR, silentW := io.Pipe()
			defer func() { _ = silentW.Close() }()
			c := newStdioClient(ServerConfig{Name: "stuck"})
			c.w, c.r = peer, bufio.NewReader(silentR)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			errs := make(chan error, 2)
			go func() { _, err := c.call(ctx, "first", nil); errs <- err }()
			<-peer.started
			// The next one waits for its turn and gives up on time.
			if _, err := c.call(deadline(t, 10*time.Millisecond), "second", nil); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("a queued call ended with %v", err)
			}
			if c.Retired() {
				t.Fatal("a call that was never sent retired the connection")
			}
			go func() { _, err := c.call(t.Context(), "third", nil); errs <- err }()
			stop(c, cancel)
			for range 2 {
				select {
				case err := <-errs:
					if err == nil {
						t.Error("a call over a dead connection succeeded")
					}
				case <-time.After(5 * time.Second):
					t.Fatal("a call is still waiting")
				}
			}
			if !c.Retired() || peer.writes.Load() != 1 {
				t.Errorf("retired %v after %d writes", c.Retired(), peer.writes.Load())
			}
			select {
			case <-peer.closed:
			case <-time.After(5 * time.Second):
				t.Error("the pipe stays open")
			}
		})
	}
}

// TestStuckServerProcess is not a test: it is the server the next one starts.
func TestStuckServerProcess(t *testing.T) {
	if os.Getenv("LLMTUI_TEST_STUCK_SERVER") != "1" {
		t.Skip("helper process")
	}
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			os.Exit(0)
		}
		var req rpcRequest
		_ = json.Unmarshal(line, &req)
		switch req.Method {
		case "initialize":
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{}}`+"\n", *req.ID)
		case "tools/list":
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"echo"}]}}`+"\n", *req.ID)
			time.Sleep(time.Minute) // reads nothing from here on
		}
	}
}

// cancelOnWrite gives up on a call as soon as its frame is being sent.
type cancelOnWrite struct {
	io.WriteCloser
	cancel context.CancelFunc
}

func (w cancelOnWrite) Write(p []byte) (int, error) {
	w.cancel()
	return w.WriteCloser.Write(p)
}

func TestServerThatStopsReadingIsReapedAndCanReconnect(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var started []*StdioClient
	factory := func(cfg ServerConfig) (Client, error) {
		client, err := StdioFactory()(cfg)
		if err == nil {
			started = append(started, client.(*StdioClient))
		}
		return client, err
	}
	r := NewRegistry([]ServerConfig{{Name: "stuck", Transport: TransportStdio, Enabled: true, Command: exe,
		Args: []string{"-test.run=^TestStuckServerProcess$"}, Env: map[string]string{"LLMTUI_TEST_STUCK_SERVER": "1"}}}, factory)
	defer r.Close()
	ctx := deadline(t, 20*time.Second)
	if err := r.Connect(ctx, "stuck"); err != nil {
		t.Fatal(err)
	}
	big := json.RawMessage(`{"text":"` + strings.Repeat("x", 2<<20) + `"}`)
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Giving up before the call is on its way would leave the connection intact.
	started[0].w = cancelOnWrite{started[0].w, cancel}
	if _, err := r.CallTool(callCtx, "stuck", "echo", big); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if s, _ := r.Get("stuck"); s.Status != StatusError || len(r.Tools()) != 0 || s.LastErr == nil {
		t.Fatalf("status %s with %d tools, %v", s.Status, len(r.Tools()), s.LastErr)
	}
	_ = started[0].Close() // waits for the teardown
	if started[0].cmd.ProcessState == nil {
		t.Error("the child was not reaped")
	}
	if err := r.Connect(ctx, "stuck"); err != nil || len(started) != 2 {
		t.Fatalf("reconnect: %v after %d starts", err, len(started))
	}
}

// One connection through its whole life: a catalog of two pages, a call with a
// ping, a foreign reply and duplicates around its answer, and then a server
// that stops reading. Every call gets its own answer or an error.
func TestConnectionFromCatalogToCancellation(t *testing.T) {
	block, blocked := make(chan struct{}), make(chan struct{}, 1)
	pongs := make(chan struct{}, 8)
	var calls atomic.Int32
	c := scriptedServer(t, func(frame map[string]any) []string {
		id := frame["id"]
		reply := func(result string) string { return fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"result":%s}`, id, result) }
		switch frame["method"] {
		case nil:
			pongs <- struct{}{}
			return nil
		case "tools/list":
			if params, _ := frame["params"].(map[string]any); params["cursor"] == "2" {
				return []string{reply(`{"tools":[{"name":"echo","inputSchema":{"type":"object"}}]}`)}
			}
			return []string{reply(`{"tools":[{"name":"first","inputSchema":{"type":"object"}}],"nextCursor":"2"}`)}
		}
		if calls.Add(1) == 3 {
			blocked <- struct{}{}
			<-block
			return nil
		}
		text := reply(fmt.Sprintf(`{"content":[{"type":"text","text":"answer %v"}]}`, id))
		return []string{
			fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,"method":"ping"}`, id),
			`{"jsonrpc":"2.0","id":9999,"result":{"content":[{"type":"text","text":"foreign"}]}}`,
			text, text,
		}
	})
	defer close(block)
	ctx := deadline(t, 10*time.Second)
	tools, err := c.ListTools(ctx)
	if err != nil || len(tools) != 2 || tools[1].Name != "echo" {
		t.Fatalf("tools %+v, %v", tools, err)
	}
	for want := 3; want <= 4; want++ {
		res, err := c.CallTool(ctx, "echo", nil)
		if err != nil || res.Content != fmt.Sprintf("answer %d", want) {
			t.Fatalf("call %d got %q, %v", want, res.Content, err)
		}
	}
	// The pings are answered beside the calls.
	for range 2 {
		select {
		case <-pongs:
		case <-ctx.Done():
			t.Fatal("a ping was not answered")
		}
	}

	callCtx, cancel := context.WithCancel(ctx)
	go func() { <-blocked; cancel() }()
	if res, err := c.CallTool(callCtx, "echo", nil); !errors.Is(err, context.Canceled) || res.Content != "" {
		t.Errorf("a cancelled call returned %q, %v", res.Content, err)
	}
	if len(pongs) != 0 || calls.Load() != 3 {
		t.Errorf("%d answers too many, %d calls instead of 3", len(pongs), calls.Load())
	}
}
