package openai

import (
	"context"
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

func newHandlerProvider(name string, h http.Handler) *Provider {
	return New(name, "http://openai.local/v1", "", WithHTTPClient(&http.Client{Transport: handlerTransport{h: h}}))
}

func TestProbeContextCapacityAcrossLMStudioLlamaServerAndVLLM(t *testing.T) {
	t.Run("lmstudio_loaded_vs_unloaded_and_inconsistent", func(t *testing.T) {
		var mode atomic.Int32
		p := newHandlerProvider("lmstudio", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v0/models" {
				http.NotFound(w, r)
				return
			}
			switch mode.Load() {
			case 0:
				_, _ = w.Write([]byte(`{"data":[{"id":"qwen3-14b","state":"loaded","loaded_context_length":16384,"max_context_length":131072}]}`))
			case 1:
				_, _ = w.Write([]byte(`{"data":[{"id":"qwen3-14b","state":"not-loaded","max_context_length":131072}]}`))
			case 2:
				_, _ = w.Write([]byte(`{"data":[{"id":"qwen3-14b","state":"loaded","loaded_context_length":262144,"max_context_length":131072}]}`))
			}
		}))

		c0, err := p.ProbeContextCapacity(context.Background(), "qwen3-14b")
		if err != nil || !c0.Authoritative || c0.AdmittedSequenceTokens != 16384 || c0.ModelMaxTokens != 131072 {
			t.Fatalf("loaded = %+v, %v", c0, err)
		}
		if got := p.CapabilitiesFor("qwen3-14b").ContextWindowTokens; got != 16384 {
			t.Fatalf("CapabilitiesFor = %d, want 16384", got)
		}

		// Model unloaded -> stale 16384 must be evicted, never replaced by 131072 max.
		mode.Store(1)
		c1, _ := p.ProbeContextCapacity(context.Background(), "qwen3-14b")
		if c1.Authoritative || c1.AdmittedSequenceTokens != 0 || c1.ModelMaxTokens != 131072 {
			t.Fatalf("unloaded = %+v", c1)
		}
		if got := p.CapabilitiesFor("qwen3-14b").ContextWindowTokens; got != 0 {
			t.Fatalf("stale ContextWindowTokens = %d, want 0", got)
		}

		// Inconsistent loaded > max rejected.
		mode.Store(2)
		c2, _ := p.ProbeContextCapacity(context.Background(), "qwen3-14b")
		if c2.Authoritative || c2.AdmittedSequenceTokens != 0 {
			t.Fatalf("inconsistent = %+v", c2)
		}
	})

	t.Run("llama_server_single_slot_vs_ambiguous_256k_two_slots_vs_asymmetric_slots", func(t *testing.T) {
		var mode atomic.Int32
		p := newHandlerProvider("llamacpp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/props":
				switch mode.Load() {
				case 0:
					_, _ = w.Write([]byte(`{"total_slots":1,"default_generation_settings":{"n_ctx":32768}}`))
				default:
					// 256K server with 2 slots: must NOT assume 256K per slot or 128K per slot without /slots!
					_, _ = w.Write([]byte(`{"total_slots":2,"default_generation_settings":{"n_ctx":262144}}`))
				}
			case "/slots":
				if mode.Load() == 2 {
					// Explicit asymmetric per-slot contexts: 64K and 192K -> guaranteed floor is 65536.
					_, _ = w.Write([]byte(`[{"id":0,"n_ctx":65536},{"id":1,"n_ctx":196608}]`))
					return
				}
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}))

		// Single-slot 32K is unambiguous.
		c0, _ := p.ProbeContextCapacity(context.Background(), "local.gguf")
		if !c0.Authoritative || c0.AdmittedSequenceTokens != 32768 || c0.TotalSlots != 1 {
			t.Fatalf("single-slot = %+v", c0)
		}

		// Multi-slot 256K without /slots is ambiguous: neither 262144 nor 131072 may be assumed!
		mode.Store(1)
		c1, _ := p.ProbeContextCapacity(context.Background(), "local.gguf")
		if c1.Authoritative || c1.AdmittedSequenceTokens != 0 || c1.TotalKVTokens != 262144 || c1.TotalSlots != 2 {
			t.Fatalf("multi-slot without /slots = %+v", c1)
		}
		if got := p.CapabilitiesFor("local.gguf").ContextWindowTokens; got != 0 {
			t.Fatalf("CapabilitiesFor assumed %d on multi-slot server without /slots", got)
		}

		// Multi-slot 256K WITH explicit asymmetric /slots uses guaranteed floor (65536), not 131072.
		mode.Store(2)
		c2, _ := p.ProbeContextCapacity(context.Background(), "local.gguf")
		if !c2.Authoritative || c2.AdmittedSequenceTokens != 65536 {
			t.Fatalf("asymmetric /slots = %+v, want floor 65536", c2)
		}
	})

	t.Run("vllm_models_and_override_validation", func(t *testing.T) {
		p := newHandlerProvider("vllm", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				_, _ = w.Write([]byte(`{"data":[{"id":"Qwen/Qwen3-8B","max_model_len":24576,"max_context_length":131072}]}`))
				return
			}
			http.NotFound(w, r)
		}))

		c, _ := p.ProbeContextCapacity(context.Background(), "Qwen/Qwen3-8B")
		if !c.Authoritative || c.AdmittedSequenceTokens != 24576 || c.ModelMaxTokens != 131072 {
			t.Fatalf("vllm = %+v", c)
		}

		// Invalid non-positive capability override fails validation.
		zero := 0
		overridden := provider.WithCapabilityOverrides(p, provider.CapabilityOverrides{ContextWindowTokens: &zero})
		if cBad, err := provider.ProbeContextCapacity(context.Background(), overridden, "Qwen/Qwen3-8B"); err == nil || cBad.Authoritative {
			t.Fatalf("accepted non-positive capability override: %+v, %v", cBad, err)
		}
	})
}
