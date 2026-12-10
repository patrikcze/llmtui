package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/patrikcze/llmtui/internal/agent"
	"github.com/patrikcze/llmtui/internal/taskgraph"
	"github.com/patrikcze/llmtui/internal/terminaltext"
	"github.com/patrikcze/llmtui/internal/tools"
)

// graphRequiredReads is what the active node's tools showed about its
// required reads. It is process memory, reset at every attempt, and filled
// only from tool results, never from model text.
type graphRequiredReads struct {
	// delivered holds the read windows per required path, unioned the same
	// conservative way the agent kernel proves an exact read.
	delivered map[string]*agent.ExecutionResult
	// failed holds the error code of a failed read another attempt cannot
	// change, per required path.
	failed map[string]string
}

// definitiveReadFailure lists the read error codes that say a required file
// cannot be had as asked: it does not exist, or the guardrails refuse it.
var definitiveReadFailure = map[string]bool{"not_found": true, "safety_block": true}

// noteRequiredReads records the active node's reads of its required files.
func (m *Model) noteRequiredReads(node taskgraph.Node, results []tools.Result) {
	if len(node.RequiredReads) == 0 {
		return
	}
	req := &m.graph.required
	for _, r := range results {
		if r.Call.Tool != tools.ToolReadFile {
			continue
		}
		clean, ok := taskgraph.CleanReadPath(r.Call.Path)
		if !ok || !requiresRead(node, clean) {
			continue
		}
		if r.Err != nil {
			if r.Meta.Error != nil && definitiveReadFailure[r.Meta.Error.Code] {
				if req.failed == nil {
					req.failed = map[string]string{}
				}
				req.failed[clean] = r.Meta.Error.Code
			}
			continue
		}
		ob, ok := readObservationFromResult(r)
		if !ok {
			continue
		}
		if req.delivered == nil {
			req.delivered = map[string]*agent.ExecutionResult{}
		}
		if req.delivered[clean] == nil {
			req.delivered[clean] = &agent.ExecutionResult{}
		}
		agent.AppendReadObservation(req.delivered[clean], ob)
	}
}

func requiresRead(node taskgraph.Node, clean string) bool {
	return slices.ContainsFunc(node.RequiredReads, func(p string) bool {
		c, ok := taskgraph.CleanReadPath(p)
		return ok && c == clean
	})
}

// graphDeliveredReads lists the active node's required reads whose whole
// content its read_file results delivered.
func (m *Model) graphDeliveredReads() []string {
	var out []string
	for _, p := range m.graph.node.RequiredReads {
		clean, ok := taskgraph.CleanReadPath(p)
		if !ok {
			continue
		}
		if exec := m.graph.required.delivered[clean]; exec != nil &&
			agent.ReadCoverageComplete(agent.CanonicalTarget(clean), exec.ReadObservations) {
			out = append(out, clean)
		}
	}
	return out
}

// graphUnavailableRead names a required read that failed definitively and
// was never delivered. Declaring a required read is the plan's statement
// that nothing substitutes for it, so the node fails rather than waits.
func (m *Model) graphUnavailableRead(delivered []string) (path, code string, ok bool) {
	for _, p := range m.graph.node.RequiredReads {
		clean, valid := taskgraph.CleanReadPath(p)
		if !valid || slices.Contains(delivered, clean) {
			continue
		}
		if code, failed := m.graph.required.failed[clean]; failed {
			return clean, code, true
		}
	}
	return "", "", false
}

// graphAssessments projects the run's per-criterion verdicts. The
// distinction between satisfied, failed, pending and not applicable is kept;
// the graph, not this projection, decides what is acceptable.
func graphAssessments(run *agent.AgentRun) []taskgraph.Assessment {
	out := make([]taskgraph.Assessment, 0, len(run.Criteria))
	for i, c := range run.Criteria {
		status := taskgraph.AssessmentPending
		switch c.Status {
		case agent.CriterionSatisfied:
			status = taskgraph.AssessmentSatisfied
		case agent.CriterionFailed:
			status = taskgraph.AssessmentFailed
		case agent.CriterionNotApplicable:
			status = taskgraph.AssessmentNotApplicable
		}
		out = append(out, taskgraph.Assessment{Criterion: i + 1, Status: status, Note: c.Note})
	}
	return out
}

// graphAssessmentLabel is a status in words for graph status.
func graphAssessmentLabel(s taskgraph.AssessmentStatus) (mark, label string) {
	switch s {
	case taskgraph.AssessmentSatisfied:
		return "✓", "satisfied"
	case taskgraph.AssessmentFailed:
		return "✗", "failed"
	case taskgraph.AssessmentNotApplicable:
		return "–", "not applicable"
	}
	return "○", "pending"
}

// writeGraphCriteria renders a node's criteria, required reads and the
// latest verdicts, so a failed node shows what was and was not met.
func (m *Model) writeGraphCriteria(b *strings.Builder, node taskgraph.Node, status taskgraph.NodeStatus) {
	clean := terminaltext.Sanitize
	verdicts := map[int]taskgraph.Assessment{}
	for _, a := range status.Assessments {
		verdicts[a.Criterion] = a
	}
	for i, criterion := range node.Criteria {
		kind := "mandatory"
		if slices.Contains(node.ConditionalCriteria, i+1) {
			kind = "conditional"
		}
		mark, label := "○", ""
		if a, ok := verdicts[i+1]; ok {
			mark, label = graphAssessmentLabel(a.Status)
			if a.Note != "" {
				label += ": " + clean(a.Note)
			}
		} else if status.Evidence[i] != "" {
			mark, label = "✓", "satisfied"
		}
		line := fmt.Sprintf("  %s %s (%s)", mark, clean(criterion), kind)
		if label != "" {
			line += " — " + label
		}
		b.WriteString(line + "\n")
	}
	for _, p := range node.RequiredReads {
		c, _ := taskgraph.CleanReadPath(p)
		mark := "○"
		if slices.Contains(status.Reads, c) {
			mark = "✓"
		}
		fmt.Fprintf(b, "  %s required read: %s\n", mark, clean(p))
	}
	if status.Code != "" {
		fmt.Fprintf(b, "  code: %s\n", status.Code)
	}
}
