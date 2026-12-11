package taskgraph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/patrikcze/llmtui/internal/provider"
)

// PlanConfig bounds the isolated, tool-free graph planning request.
type PlanConfig struct {
	Model        string
	MaxTokens    int
	Timeout      time.Duration
	Limits       Limits
	AllowRepair  bool
	AdmitRequest func(promptEstimate, maxTokens int) error
}

// PlanInput supplies the immutable user task and caller-owned capability sets.
type PlanInput struct {
	GraphID       string
	Task          string
	AllowedTools  []string
	ReadOnlyTools []string
	// ToolSummaries maps allowed tools to a one-line description of what
	// each does. Tools without one (MCP tools, whose descriptions are
	// untrusted) are offered by name only.
	ToolSummaries map[string]string
	MaxBudget     Usage
}

// PlanOutput returns the validated graph and exact usage charged across initial
// planning and optional bounded repair.
type PlanOutput struct {
	Graph          *Graph
	Used           Usage
	RepairRequired bool
}

const plannerSystemPrompt = `You decompose a user request into a bounded, fixed JSON task graph (schema version 1).
Rules:
- Emit ONLY one valid JSON object matching the Spec schema:
  {"version":1,"id":"...","goal":"...","nodes":[{"id":"...","objective":"...","depends_on":[...],"optional":false,"effect":"read|write|external","tools":[...],"inputs":["dep/output"],"outputs":[{"name":"...","type":"text"}],"criteria":["..."],"conditional_criteria":[],"required_reads":[],"max_attempts":1,"limits":{"model_requests":4,"tokens":8192,"tool_calls":8},"timeout":"2m"}]}
- Never add unknown fields, markdown fences, prose, executable workflow code, or back-edges.
- Preserve the user's goal verbatim in "goal".
- Name tools ONLY from the caller's allowed_tools list. A node with "effect":"read" may name ONLY tools from read_only_tools.
- "tool_summaries" says what each tool does. A node's "tools" are the only tools its step is told about and can call, so give each node every tool its objective needs.
- web_search returns only titles, URLs and snippets, not page contents. Find and read web pages in the same node: give it web_search and web_fetch, or web_research. Do not split searching and reading into separate nodes.
- A node naming any tool outside read_only_tools is not "read": web tools make it "external", and file changes or commands make it "write".
- "inputs" lists ONLY outputs of nodes named in that node's "depends_on", each as "node_id/output_name". Never put file names or paths in "inputs": a node reads files with its tools, and its objective names the files. A first node has "inputs":[].
- Every output type is "text".
- Use independent read-only analysis nodes followed by a synthesis or action node when decomposition helps; keep the graph small (1 to 6 nodes).
- Every node needs concrete, verifiable criteria and positive model_requests and tokens limits.
- Every entry in "criteria" is mandatory: it must be true for the node to succeed. Never write a criterion that is met by reporting a failure, such as "the file is read or its absence is reported": reporting that something could not be done is a diagnostic, not success.
- A criterion that applies only in some situations states its condition ("if a row is malformed, it is named") and its number, counted from 1, goes in "conditional_criteria". At least one criterion stays mandatory. Leave "conditional_criteria" empty when every criterion must hold.
- A node that must read workspace files lists each path in "required_reads" and names "read_file" in "tools". Its criteria then say the file is read in full, unconditionally. The node fails if a required file cannot be read; no other source may stand in for it.`

// NewID generates a random hex identifier suitable for a graph run.
func NewID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate graph id: %w", err)
	}
	return "graph-" + hex.EncodeToString(b), nil
}

// Plan performs an isolated, tool-free request to propose a task graph, then
// validates the DAG, pins the user's immutable goal, and checks that every
// node's tools and effect labels obey AllowedTools and ReadOnlyTools.
// At most one repair attempt is made when AllowRepair is true, and every
// provider invocation is charged in PlanOutput.Used.
func Plan(ctx context.Context, client provider.Provider, cfg PlanConfig, in PlanInput) (PlanOutput, error) {
	if client == nil {
		return PlanOutput{}, errors.New("taskgraph plan: provider is unavailable")
	}
	task := strings.TrimSpace(in.Task)
	if task == "" {
		return PlanOutput{}, invalid("task is required")
	}
	limits := cfg.Limits.withDefaults()
	// Cutting the task would drop the user's constraints, so refuse instead.
	if len(task) > limits.TextBytes {
		return PlanOutput{}, invalid("task is %d bytes, over the %d byte limit; shorten it", len(task), limits.TextBytes)
	}
	graphID := strings.TrimSpace(in.GraphID)
	if !validID(graphID) {
		id, err := NewID()
		if err != nil {
			return PlanOutput{}, err
		}
		graphID = id
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 2048
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 2 * time.Minute
	}
	callCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	envelope, err := json.Marshal(struct {
		GraphID       string            `json:"graph_id"`
		Goal          string            `json:"goal"`
		AllowedTools  []string          `json:"allowed_tools"`
		ReadOnlyTools []string          `json:"read_only_tools"`
		ToolSummaries map[string]string `json:"tool_summaries,omitempty"`
		MaxNodes      int               `json:"max_nodes"`
		MaxBudget     Usage             `json:"max_budget,omitempty"`
	}{
		GraphID:       graphID,
		Goal:          task,
		AllowedTools:  in.AllowedTools,
		ReadOnlyTools: in.ReadOnlyTools,
		ToolSummaries: in.ToolSummaries,
		MaxNodes:      limits.Nodes,
		MaxBudget:     in.MaxBudget,
	})
	if err != nil {
		return PlanOutput{}, err
	}

	var totalUsed Usage
	firstRaw, firstUsed, firstErr := requestPlanText(callCtx, client, cfg, []provider.Message{
		{Role: provider.RoleSystem, Content: plannerSystemPrompt},
		{Role: provider.RoleUser, Content: "Propose a bounded JSON task graph for this input:\n" + string(envelope)},
	})
	totalUsed = add(totalUsed, firstUsed)
	if firstErr != nil {
		return PlanOutput{Used: totalUsed}, firstErr
	}

	g, valErr := parseAndValidateProposedPlan(firstRaw, graphID, task, limits, in.AllowedTools, in.ReadOnlyTools)
	if valErr == nil {
		return PlanOutput{Graph: g, Used: totalUsed}, nil
	}
	if !cfg.AllowRepair {
		return PlanOutput{Used: totalUsed}, valErr
	}

	repairRaw, repairUsed, repairReqErr := requestPlanText(callCtx, client, cfg, []provider.Message{
		{Role: provider.RoleSystem, Content: plannerSystemPrompt},
		{Role: provider.RoleUser, Content: fmt.Sprintf(
			"Your previous plan was rejected (%v). Emit ONLY a corrected JSON Spec for:\n%s",
			valErr, string(envelope),
		)},
	})
	totalUsed = add(totalUsed, repairUsed)
	if repairReqErr != nil {
		return PlanOutput{Used: totalUsed, RepairRequired: true}, repairReqErr
	}
	g, valErr = parseAndValidateProposedPlan(repairRaw, graphID, task, limits, in.AllowedTools, in.ReadOnlyTools)
	return PlanOutput{Graph: g, Used: totalUsed, RepairRequired: true}, valErr
}

func requestPlanText(ctx context.Context, client provider.Provider, cfg PlanConfig, msgs []provider.Message) (string, Usage, error) {
	promptEst := 0
	for _, m := range msgs {
		promptEst += provider.EstimateMessageTokens(m)
	}
	if cfg.AdmitRequest != nil {
		if err := cfg.AdmitRequest(promptEst, cfg.MaxTokens); err != nil {
			return "", Usage{}, err
		}
	}
	req := provider.ChatRequest{
		Model:       cfg.Model,
		Messages:    msgs,
		Temperature: 0,
		TopP:        1,
		MaxTokens:   cfg.MaxTokens,
		Stream:      false,
		Isolated:    true, // keep separate from executor KV sequence
	}
	events, err := client.Chat(ctx, req)
	if err != nil {
		return "", Usage{ModelRequests: 1, Tokens: promptEst}, err
	}
	var raw strings.Builder
	var usage *provider.Usage
	var done, truncated bool
	for ev := range events {
		switch ev.Type {
		case provider.EventDelta:
			raw.WriteString(ev.Delta)
		case provider.EventDone:
			usage = ev.Usage
			done, truncated = true, ev.Truncated
		case provider.EventError:
			tokens := promptEst + provider.EstimateTokens(raw.String())
			return "", Usage{ModelRequests: 1, Tokens: tokens}, ev.Err
		}
	}
	tokens := promptEst + provider.EstimateTokens(raw.String())
	if usage != nil && usage.TotalTokens > 0 {
		tokens = usage.TotalTokens
	}
	spent := Usage{ModelRequests: 1, Tokens: tokens}
	switch {
	case ctx.Err() != nil:
		return "", spent, ctx.Err()
	case !done:
		return "", spent, provider.ErrStreamInterrupted
	case truncated:
		return "", spent, errors.New("the plan was cut off by the response token limit")
	}
	return raw.String(), spent, nil
}

func parseAndValidateProposedPlan(raw, graphID, immutableGoal string, limits Limits, allowedTools, readOnlyTools []string) (*Graph, error) {
	cleaned := extractJSONObject(raw)
	// First decode strictly so unknown fields and trailing data are rejected.
	if _, err := Decode([]byte(cleaned), limits); err != nil {
		return nil, err
	}
	var spec Spec
	if err := json.Unmarshal([]byte(cleaned), &spec); err != nil {
		return nil, invalid("%v", err)
	}
	// Pin graph ID and immutable user goal so a planner cannot substitute a
	// different task while keeping the user's constraints intact.
	spec.ID = graphID
	spec.Goal = immutableGoal
	g, err := New(spec, limits)
	if err != nil {
		return nil, err
	}
	if err := CheckCapabilities(g, allowedTools, readOnlyTools); err != nil {
		return nil, err
	}
	return g, nil
}

// CheckCapabilities verifies every node's declared tools and effect label
// against the caller's allowed and read-only sets.
func CheckCapabilities(g *Graph, allowedTools, readOnlyTools []string) error {
	for _, id := range g.order {
		node, _ := g.Node(id)
		for _, tool := range node.Tools {
			if !slices.Contains(allowedTools, tool) {
				return fmt.Errorf("%w: node %q: %q", ErrNotAllowed, id, tool)
			}
			if node.Effect == EffectRead && !slices.Contains(readOnlyTools, tool) {
				return fmt.Errorf("%w: node %q is declared read but %q is not read-only", ErrNotAllowed, id, tool)
			}
		}
	}
	return nil
}

func extractJSONObject(s string) string {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "```") {
		if nl := strings.IndexByte(trimmed, '\n'); nl >= 0 {
			trimmed = trimmed[nl+1:]
			if end := strings.LastIndex(trimmed, "```"); end >= 0 {
				trimmed = trimmed[:end]
			}
		}
	}
	return strings.TrimSpace(trimmed)
}
