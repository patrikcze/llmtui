package openai

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/patrikcze/llmtui/internal/provider"
)

// ProbeContextCapacity inspects local OpenAI-compatible metadata endpoints to
// determine the actual server-admitted per-sequence context window without
// mistaking architectural model maximums or multi-slot KV pools for per-request
// capacity:
//   - LM Studio (/api/v0/models): uses loaded_context_length only when state is
//     "loaded" and consistent with max_context_length.
//   - vLLM / OpenAI-compatible (/v1/models): uses max_model_len when present and
//     consistent with optional max_context_length.
//   - llama.cpp llama-server (/props and optional /slots): uses n_ctx directly
//     only when total_slots == 1. For multi-slot servers, total or default n_ctx
//     is never divided by slot count; per-sequence capacity is reported
//     authoritative only when /slots explicitly reports every slot's positive
//     n_ctx (using the guaranteed floor across slots).
func (p *Provider) ProbeContextCapacity(ctx context.Context, model string) (provider.ContextCapacity, error) {
	model = strings.TrimSpace(model)
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	// 1. LM Studio /api/v0/models carries authoritative loaded_context_length vs max_context_length.
	if capInfo, matched := p.probeLMStudioCapacity(probeCtx, model); matched {
		p.storeCachedCapacity(model, capInfo)
		return capInfo, nil
	}
	// 2. llama.cpp llama-server /props (+ /slots for multi-slot disambiguation).
	if capInfo, matched := p.probeLlamaServerCapacity(probeCtx); matched {
		p.storeCachedCapacity(model, capInfo)
		return capInfo, nil
	}
	// 3. vLLM / TGI extended /v1/models entry (max_model_len).
	if capInfo, matched := p.probeVLLMModelsCapacity(probeCtx, model); matched {
		p.storeCachedCapacity(model, capInfo)
		return capInfo, nil
	}

	p.clearCachedCapacity(model)
	return provider.ContextCapacity{
		Backend: p.name,
		Note:    "OpenAI-compatible server did not advertise verified per-sequence context capacity",
	}, nil
}

func (p *Provider) storeCachedCapacity(model string, c provider.ContextCapacity) {
	if model == "" {
		return
	}
	p.capMu.Lock()
	if p.probedCap == nil {
		p.probedCap = make(map[string]provider.ContextCapacity)
	}
	p.probedCap[model] = c
	p.capMu.Unlock()
}

func (p *Provider) clearCachedCapacity(model string) {
	if model == "" {
		return
	}
	p.capMu.Lock()
	delete(p.probedCap, model)
	p.capMu.Unlock()
}

func (p *Provider) getRootJSON(ctx context.Context, path string, dst any) bool {
	root := strings.TrimSuffix(p.baseURL, "/v1")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+path, nil)
	if err != nil {
		return false
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	return provider.DecodeJSONLimited(resp.Body, dst) == nil
}

type lmStudioCapacityResponse struct {
	Data []struct {
		ID                  string `json:"id"`
		State               string `json:"state"`
		MaxContextLength    *int   `json:"max_context_length"`
		LoadedContextLength *int   `json:"loaded_context_length"`
	} `json:"data"`
}

func (p *Provider) probeLMStudioCapacity(ctx context.Context, model string) (provider.ContextCapacity, bool) {
	if model == "" {
		return provider.ContextCapacity{}, false
	}
	var out lmStudioCapacityResponse
	if !p.getRootJSON(ctx, "/api/v0/models", &out) || len(out.Data) == 0 {
		return provider.ContextCapacity{}, false
	}
	for _, entry := range out.Data {
		if entry.ID != model {
			continue
		}
		var maxCtx, loadedCtx int
		if entry.MaxContextLength != nil {
			maxCtx = *entry.MaxContextLength
		}
		if entry.LoadedContextLength != nil {
			loadedCtx = *entry.LoadedContextLength
		}
		if maxCtx < 0 || loadedCtx < 0 {
			return provider.ContextCapacity{
				Backend: "lmstudio",
				Note:    "LM Studio reported negative context length metadata",
			}, true
		}
		if !strings.EqualFold(entry.State, "loaded") {
			return provider.ContextCapacity{
				Backend:        "lmstudio",
				ModelMaxTokens: max(0, maxCtx),
				Note:           fmt.Sprintf("model state is %q; loaded per-instance context is unavailable", entry.State),
			}, true
		}
		if loadedCtx <= 0 {
			return provider.ContextCapacity{
				Backend:        "lmstudio",
				ModelMaxTokens: max(0, maxCtx),
				Note:           "loaded model did not report loaded_context_length",
			}, true
		}
		if maxCtx > 0 && loadedCtx > maxCtx {
			return provider.ContextCapacity{
				Backend:        "lmstudio",
				ModelMaxTokens: maxCtx,
				Note:           fmt.Sprintf("inconsistent metadata: loaded_context_length (%d) exceeds max_context_length (%d)", loadedCtx, maxCtx),
			}, true
		}
		return provider.ContextCapacity{
			Backend:                "lmstudio",
			AdmittedSequenceTokens: loadedCtx,
			ModelMaxTokens:         max(0, maxCtx),
			Authoritative:          true,
			Note:                   "LM Studio loaded instance context",
		}, true
	}
	return provider.ContextCapacity{}, false
}

type llamaServerPropsResponse struct {
	TotalSlots                *int `json:"total_slots"`
	NCtx                      *int `json:"n_ctx"`
	DefaultGenerationSettings *struct {
		NCtx *int `json:"n_ctx"`
	} `json:"default_generation_settings"`
}

type llamaServerSlot struct {
	ID   int  `json:"id"`
	NCtx *int `json:"n_ctx"`
}

func (p *Provider) probeLlamaServerCapacity(ctx context.Context) (provider.ContextCapacity, bool) {
	var props llamaServerPropsResponse
	if !p.getRootJSON(ctx, "/props", &props) {
		return provider.ContextCapacity{}, false
	}
	if props.TotalSlots == nil && props.NCtx == nil && props.DefaultGenerationSettings == nil {
		return provider.ContextCapacity{}, false
	}
	totalSlots := 0
	if props.TotalSlots != nil {
		totalSlots = *props.TotalSlots
	}
	topNCtx := 0
	if props.NCtx != nil {
		topNCtx = *props.NCtx
	}
	defNCtx := 0
	if props.DefaultGenerationSettings != nil && props.DefaultGenerationSettings.NCtx != nil {
		defNCtx = *props.DefaultGenerationSettings.NCtx
	}
	if totalSlots < 0 || topNCtx < 0 || defNCtx < 0 {
		return provider.ContextCapacity{
			Backend: "llama-server",
			Note:    "llama-server /props reported negative slot or n_ctx metadata",
		}, true
	}
	reportedNCtx := defNCtx
	if reportedNCtx == 0 {
		reportedNCtx = topNCtx
	}
	if totalSlots == 1 {
		if topNCtx > 0 && defNCtx > 0 && topNCtx != defNCtx {
			return provider.ContextCapacity{
				Backend:       "llama-server",
				TotalKVTokens: max(topNCtx, defNCtx),
				TotalSlots:    1,
				Note:          fmt.Sprintf("inconsistent single-slot /props n_ctx (%d vs %d)", topNCtx, defNCtx),
			}, true
		}
		if reportedNCtx <= 0 {
			return provider.ContextCapacity{
				Backend:    "llama-server",
				TotalSlots: 1,
				Note:       "llama-server /props omitted n_ctx",
			}, true
		}
		return provider.ContextCapacity{
			Backend:                "llama-server",
			AdmittedSequenceTokens: reportedNCtx,
			TotalKVTokens:          reportedNCtx,
			TotalSlots:             1,
			Authoritative:          true,
			Note:                   "llama-server single-slot n_ctx",
		}, true
	}

	// Multi-slot or unknown-slot server: never treat total KV as per-slot and
	// never assume total / slots (slots can be asymmetric or version-ambiguous).
	// Consult /slots when exposed; require every slot to advertise a positive n_ctx.
	var slots []llamaServerSlot
	if totalSlots > 1 && p.getRootJSON(ctx, "/slots", &slots) && len(slots) == totalSlots {
		minSlot := 0
		maxSlot := 0
		sumSlots := 0
		valid := true
		for _, slot := range slots {
			if slot.NCtx == nil || *slot.NCtx <= 0 {
				valid = false
				break
			}
			n := *slot.NCtx
			sumSlots += n
			if minSlot == 0 || n < minSlot {
				minSlot = n
			}
			if n > maxSlot {
				maxSlot = n
			}
		}
		if valid && (topNCtx == 0 || sumSlots <= topNCtx || maxSlot <= reportedNCtx) {
			note := fmt.Sprintf("verified from /slots across %d uniform slots", totalSlots)
			if minSlot != maxSlot {
				note = fmt.Sprintf("asymmetric /slots (%d..%d across %d slots); using guaranteed floor %d",
					minSlot, maxSlot, totalSlots, minSlot)
			}
			return provider.ContextCapacity{
				Backend:                "llama-server",
				AdmittedSequenceTokens: minSlot,
				TotalKVTokens:          max(sumSlots, reportedNCtx),
				TotalSlots:             totalSlots,
				Authoritative:          true,
				Note:                   note,
			}, true
		}
	}

	return provider.ContextCapacity{
		Backend:       "llama-server",
		TotalKVTokens: reportedNCtx,
		TotalSlots:    totalSlots,
		Note: fmt.Sprintf(
			"llama-server reports total_slots=%d and n_ctx=%d without explicit /slots per-sequence guarantee; set context.max_context_tokens",
			totalSlots, reportedNCtx,
		),
	}, true
}

type vllmModelsCapacityResponse struct {
	Data []struct {
		ID               string `json:"id"`
		MaxModelLen      *int   `json:"max_model_len"`
		MaxContextLength *int   `json:"max_context_length"`
	} `json:"data"`
}

func (p *Provider) probeVLLMModelsCapacity(ctx context.Context, model string) (provider.ContextCapacity, bool) {
	if model == "" {
		return provider.ContextCapacity{}, false
	}
	req, err := p.newRequest(ctx, http.MethodGet, "/models", nil)
	if err != nil {
		return provider.ContextCapacity{}, false
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return provider.ContextCapacity{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return provider.ContextCapacity{}, false
	}
	var out vllmModelsCapacityResponse
	if err := provider.DecodeJSONLimited(resp.Body, &out); err != nil {
		return provider.ContextCapacity{}, false
	}
	for _, entry := range out.Data {
		if entry.ID != model || (entry.MaxModelLen == nil && entry.MaxContextLength == nil) {
			continue
		}
		var maxLen, maxCtx int
		if entry.MaxModelLen != nil {
			maxLen = *entry.MaxModelLen
		}
		if entry.MaxContextLength != nil {
			maxCtx = *entry.MaxContextLength
		}
		if maxLen < 0 || maxCtx < 0 {
			return provider.ContextCapacity{
				Backend: "vllm",
				Note:    "/v1/models reported negative max_model_len",
			}, true
		}
		if maxLen > 0 {
			if maxCtx > 0 && maxLen > maxCtx {
				return provider.ContextCapacity{
					Backend:        "vllm",
					ModelMaxTokens: maxCtx,
					Note:           fmt.Sprintf("inconsistent /v1/models metadata: max_model_len (%d) exceeds max_context_length (%d)", maxLen, maxCtx),
				}, true
			}
			return provider.ContextCapacity{
				Backend:                "vllm",
				AdmittedSequenceTokens: maxLen,
				ModelMaxTokens:         maxCtx,
				Authoritative:          true,
				Note:                   "vLLM admitted max_model_len from /v1/models",
			}, true
		}
		// Only max_context_length (architectural max) was advertised, not admitted max_model_len.
		return provider.ContextCapacity{
			Backend:        p.name,
			ModelMaxTokens: maxCtx,
			Note:           "/v1/models advertised max_context_length without admitted max_model_len",
		}, true
	}
	return provider.ContextCapacity{}, false
}
