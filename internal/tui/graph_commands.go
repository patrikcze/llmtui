package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/terminaltext"
)

const graphUsage = "usage: /graph [status|on|off|plan <task>|approve <digest>|cancel|resume [id]]"

func cmdGraph(m *Model, args string) tea.Cmd {
	if m.graph == nil {
		m.configureGraph()
	}
	g := m.graph
	sub, rest := splitArgs(args)
	rest = strings.TrimSpace(rest)
	switch sub {
	case "", "status":
		m.notice = fmt.Sprintf("task graphs %s · %s", onOff(g.on), g.phase)
		if g.plan != nil {
			m.openModalOverlay("Task graph", scrollHint, m.graphOverlay)
		}
		return nil
	case "on":
		g.on = true
		m.notice = "task graphs on — /graph plan <task> proposes a plan; nothing runs until you approve it"
		return nil
	case "off":
		if g.active() {
			return m.fail("a task graph is running; use /graph cancel first")
		}
		g.on, g.phase, g.plan, g.run, g.restore = false, graphIdle, nil, nil, nil
		m.notice = "task graphs off"
		return nil
	case "plan":
		if rest == "" {
			return m.fail(graphUsage)
		}
		return m.planGraph(rest)
	case "approve":
		return m.approveGraph(rest)
	case "cancel":
		if g.phase == graphReview {
			g.phase, g.plan, g.restore = graphIdle, nil, nil
			m.dropModal()
			m.notice = "task graph plan discarded"
			return nil
		}
		if !g.active() {
			return m.fail("no task graph is running")
		}
		return m.cancelGraph("cancelled by /graph cancel")
	case "resume":
		return m.resumeGraph(rest)
	default:
		return m.fail(graphUsage)
	}
}

// graphOverlay renders the plan and, once approved, each node's state. Plan
// text comes from the model, so it is sanitized.
func (m *Model) graphOverlay() string {
	g := m.graph
	if g == nil || g.plan == nil {
		return "no task graph"
	}
	clean := terminaltext.Sanitize
	var b strings.Builder
	m.kv(&b, "goal", clean(g.plan.Goal()))
	m.kv(&b, "plan digest", g.plan.Digest()[:16])
	if g.run != nil {
		used, budget := g.run.Used(), m.graphBudget()
		m.kv(&b, "used", fmt.Sprintf("%d/%d requests · %d/%d tokens · %d/%d tool calls",
			used.ModelRequests, budget.ModelRequests, used.Tokens, budget.Tokens, used.ToolCalls, budget.ToolCalls))
	}
	for _, id := range g.plan.Order() {
		node, _ := g.plan.Node(id)
		state := "not started"
		reason := ""
		var evidence map[int]string
		switch {
		case g.run != nil:
			status := g.run.Status(id)
			state, reason, evidence = string(status.State), status.Reason, status.Evidence
		case g.restore != nil:
			status := g.restore.Nodes[id]
			state, reason, evidence = string(status.State), status.Reason, status.Evidence
		}
		fmt.Fprintf(&b, "\n%s  [%s]  %s\n", id, node.Effect, state)
		fmt.Fprintf(&b, "  %s\n", clean(node.Objective))
		if len(node.DependsOn) > 0 {
			fmt.Fprintf(&b, "  after: %s\n", strings.Join(node.DependsOn, ", "))
		}
		if len(node.Tools) > 0 {
			fmt.Fprintf(&b, "  tools: %s\n", clean(strings.Join(node.Tools, ", ")))
		}
		for i, criterion := range node.Criteria {
			mark := "○"
			if evidence[i] != "" {
				mark = "✓"
			}
			fmt.Fprintf(&b, "  %s %s\n", mark, clean(criterion))
		}
		if reason != "" {
			fmt.Fprintf(&b, "  reason: %s\n", clean(reason))
		}
	}
	if g.phase == graphReview {
		fmt.Fprintf(&b, "\n/graph approve %s runs this plan. Tool calls still ask for their own approval.\n", g.plan.Digest()[:8])
	}
	return b.String()
}
