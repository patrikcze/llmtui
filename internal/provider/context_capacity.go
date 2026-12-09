package provider

import (
	"context"
	"fmt"
	"strings"
)

// ContextCapacity distinguishes a model's architectural maximum, a server's
// multi-slot KV pool, and the actual per-sequence request window admitted by
// the backend.
//
// Only when Authoritative is true and AdmittedSequenceTokens > 0 may callers
// treat AdmittedSequenceTokens as a verified provider context window.
// Otherwise callers fall back to an explicit user override, model profile
// estimate, or conservative fallback and surface Note in diagnostics.
type ContextCapacity struct {
	Backend                string
	AdmittedSequenceTokens int
	ModelMaxTokens         int
	TotalKVTokens          int
	TotalSlots             int
	Authoritative          bool
	Note                   string
}

// Summary formats ContextCapacity for `llmtui doctor`, `/doctor`, and `/context`.
func (c ContextCapacity) Summary() string {
	var parts []string
	if c.Backend != "" {
		parts = append(parts, c.Backend)
	}
	if c.Authoritative && c.AdmittedSequenceTokens > 0 {
		parts = append(parts, fmt.Sprintf("admitted %d tokens/sequence (verified)", c.AdmittedSequenceTokens))
	} else {
		parts = append(parts, "per-sequence capacity unverified")
	}
	if c.ModelMaxTokens > 0 {
		parts = append(parts, fmt.Sprintf("model max %d", c.ModelMaxTokens))
	}
	if c.TotalSlots > 0 {
		if c.TotalKVTokens > 0 {
			parts = append(parts, fmt.Sprintf("slots %d (reported KV %d)", c.TotalSlots, c.TotalKVTokens))
		} else {
			parts = append(parts, fmt.Sprintf("slots %d", c.TotalSlots))
		}
	}
	if note := strings.TrimSpace(c.Note); note != "" {
		parts = append(parts, note)
	}
	return strings.Join(parts, " · ")
}

// ContextCapacityProber is implemented by providers that can inspect live or
// runtime metadata to distinguish per-sequence capacity from model maximums.
type ContextCapacityProber interface {
	ProbeContextCapacity(ctx context.Context, model string) (ContextCapacity, error)
}

// ProbeContextCapacity queries p when it supports live capacity discovery, or
// synthesizes a report from static CapabilitiesFor otherwise.
func ProbeContextCapacity(ctx context.Context, p Provider, model string) (ContextCapacity, error) {
	if p == nil {
		return ContextCapacity{Note: "no provider configured"}, nil
	}
	if prober, ok := p.(ContextCapacityProber); ok {
		return prober.ProbeContextCapacity(ctx, model)
	}
	caps := CapabilitiesFor(p, model)
	if caps.ContextWindowTokens > 0 {
		return ContextCapacity{
			Backend:                p.Name(),
			AdmittedSequenceTokens: caps.ContextWindowTokens,
			Authoritative:          true,
			Note:                   "reported by provider capabilities",
		}, nil
	}
	return ContextCapacity{
		Backend: p.Name(),
		Note:    "backend does not advertise per-sequence context capacity",
	}, nil
}
