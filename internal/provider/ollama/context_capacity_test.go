package ollama

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/patrikcze/llmtui/internal/provider"
)

type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func TestProbeContextCapacityDistinguishesNumCtxFromModelMaxAndRefreshesStale(t *testing.T) {
	var phase atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/show":
			switch phase.Load() {
			case 0:
				// Explicit Modelfile num_ctx smaller than 128K model max.
				_, _ = w.Write([]byte(`{"parameters":"temperature 0.2\nnum_ctx 16384\n","model_info":{"qwen3.context_length":131072}}`))
			case 1:
				// Model reloaded without explicit num_ctx: only architectural max reported.
				_, _ = w.Write([]byte(`{"parameters":"temperature 0.2\n","model_info":{"qwen3.context_length":131072}}`))
			case 2:
				// Inconsistent num_ctx exceeding architectural max.
				_, _ = w.Write([]byte(`{"parameters":"num_ctx 262144\n","model_info":{"qwen3.context_length":131072}}`))
			case 3:
				// Missing metadata / 404.
				http.NotFound(w, r)
			}
		case "/api/chat":
			// Interrupted stream without done:true must never emit tool calls.
			_, _ = w.Write([]byte(`{"message":{"role":"assistant","tool_calls":[{"function":{"name":"write_file","arguments":{"path":"x","content":"y"}}}]}}` + "\n"))
		default:
			http.NotFound(w, r)
		}
	})

	p := New("http://ollama.local", WithHTTPClient(&http.Client{Transport: handlerTransport{h: handler}}))

	// Phase 0: explicit num_ctx=16384 is authoritative.
	cap0, err := p.ProbeContextCapacity(context.Background(), "qwen3:8b")
	if err != nil {
		t.Fatalf("phase 0 err: %v", err)
	}
	if !cap0.Authoritative || cap0.AdmittedSequenceTokens != 16384 || cap0.ModelMaxTokens != 131072 {
		t.Fatalf("phase 0 = %+v", cap0)
	}
	if got := p.CapabilitiesFor("qwen3:8b").ContextWindowTokens; got != 16384 {
		t.Fatalf("CapabilitiesFor = %d, want 16384", got)
	}

	// Phase 1: model reloaded without num_ctx — architectural max must NOT be used
	// as admitted context, and stale 16384 must be cleared.
	phase.Store(1)
	cap1, err := p.ProbeContextCapacity(context.Background(), "qwen3:8b")
	if err != nil {
		t.Fatalf("phase 1 err: %v", err)
	}
	if cap1.Authoritative || cap1.AdmittedSequenceTokens != 0 || cap1.ModelMaxTokens != 131072 {
		t.Fatalf("phase 1 = %+v, want unverified with model max 131072", cap1)
	}
	if got := p.CapabilitiesFor("qwen3:8b").ContextWindowTokens; got != 0 {
		t.Fatalf("stale ContextWindowTokens persisted: got %d, want 0", got)
	}

	// Phase 2: inconsistent num_ctx > model_max rejected as non-authoritative.
	phase.Store(2)
	cap2, err := p.ProbeContextCapacity(context.Background(), "qwen3:8b")
	if err != nil {
		t.Fatalf("phase 2 err: %v", err)
	}
	if cap2.Authoritative || cap2.AdmittedSequenceTokens != 0 {
		t.Fatalf("phase 2 accepted inconsistent num_ctx: %+v", cap2)
	}

	// Phase 3: endpoint error clears cache and reports error cleanly.
	phase.Store(3)
	if cap3, err := p.ProbeContextCapacity(context.Background(), "qwen3:8b"); err == nil || cap3.Authoritative {
		t.Fatalf("phase 3 expected error and non-authoritative report, got %+v, %v", cap3, err)
	}

	// Interrupted stream emits ErrStreamInterrupted and zero EventDone tool calls.
	ch, err := p.Chat(context.Background(), provider.ChatRequest{
		Model:    "qwen3:8b",
		Stream:   true,
		Messages: []provider.Message{{Role: provider.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var sawInterrupted bool
	for ev := range ch {
		if ev.Type == provider.EventDone && len(ev.ToolCalls) > 0 {
			t.Fatal("interrupted Ollama stream emitted unverified tool calls on EventDone")
		}
		if ev.Type == provider.EventError && errors.Is(ev.Err, provider.ErrStreamInterrupted) {
			sawInterrupted = true
		}
	}
	if !sawInterrupted {
		t.Fatal("expected ErrStreamInterrupted on truncated Ollama stream")
	}
}
