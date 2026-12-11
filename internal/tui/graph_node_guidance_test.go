package tui

import (
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/tools"
)

// systemText joins a request's system messages.
func systemText(req provider.ChatRequest) string {
	var b strings.Builder
	for _, msg := range req.Messages {
		if msg.Role == provider.RoleSystem {
			b.WriteString(msg.Content + "\n")
		}
	}
	return b.String()
}

// nodeRequests returns the executor requests of graph nodes.
func nodeRequests(reqs []provider.ChatRequest) []provider.ChatRequest {
	var out []provider.ChatRequest
	for _, req := range reqs {
		if strings.HasPrefix(lastUserContent(req), "[task graph node") {
			out = append(out, req)
		}
	}
	return out
}

// mentionsToolName reports name appearing as a whole word, so read_file is
// not found inside read_multiple_files.
func mentionsToolName(text, name string) bool {
	isName := func(c byte) bool {
		return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
	}
	for i := 0; ; {
		j := strings.Index(text[i:], name)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(name)
		if (start == 0 || !isName(text[start-1])) && (end == len(text) || !isName(text[end])) {
			return true
		}
		i = end
	}
}

// A node offered only web_search used to be told, by its system prompt and
// by web_search's own description, to web_fetch the best URL and to prefer
// web_research. A small model obeyed, and every such call was refused. The
// node's guidance and tool descriptions now name only its own tools.
func TestGraphNodeGuidanceNamesOnlyItsTools(t *testing.T) {
	others := []string{
		tools.ToolWebFetch, tools.ToolWebResearch, tools.ToolWriteFile, tools.ToolEditFile,
		tools.ToolRunCommand, tools.ToolReadFile, tools.ToolGlob, tools.ToolLocalContext,
	}
	for name, native := range map[string]bool{"native": true, "fenced": false} {
		t.Run(name, func(t *testing.T) {
			m, prov := configureGraphTestModel(t,
				graphPlanStep(graphNodeJSON("a", "external", []string{tools.ToolWebSearch})),
				answerStep("found https://example.test/forecast"), passStep(),
			)
			m.toolsNative, m.webOn = native, true
			planAndApprove(t, m, "find a forecast page")

			reqs := nodeRequests(prov.requests)
			if len(reqs) == 0 {
				t.Fatal("no node request was sent")
			}
			for _, req := range reqs {
				text := systemText(req)
				if !mentionsToolName(text, tools.ToolWebSearch) {
					t.Errorf("node guidance does not name its own tool:\n%s", text)
				}
				for _, other := range others {
					if mentionsToolName(text, other) {
						t.Errorf("node guidance names %s, which the node does not have:\n%s", other, text)
					}
				}
				for _, spec := range req.Tools {
					for _, other := range others {
						if mentionsToolName(spec.Description, other) {
							t.Errorf("%s description names %s: %q", spec.Name, other, spec.Description)
						}
					}
				}
			}
		})
	}
}

// When a node asks for a tool it does not have, the refusal names the
// tools it does have, so the model can finish with them.
func TestGraphNodeRefusalListsItsOwnTools(t *testing.T) {
	m, prov := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile, tools.ToolGlob})),
		agentScriptStep{toolCalls: []provider.ToolCall{{ID: "c1", Name: tools.ToolWriteFile, Arguments: `{"path":"x.txt","content":"x"}`}}},
		answerStep("read nothing"), passStep(),
	)
	planAndApprove(t, m, "look only")

	var refusal string
	for _, req := range prov.requests {
		for _, msg := range req.Messages {
			if msg.Role == provider.RoleTool && strings.Contains(msg.Content, "is not available to task graph node") {
				refusal = msg.Content
			}
		}
	}
	if refusal == "" {
		t.Fatal("the model never saw a refusal")
	}
	for _, want := range []string{tools.ToolReadFile, tools.ToolGlob} {
		if !strings.Contains(refusal, want) {
			t.Errorf("refusal does not list %s: %q", want, refusal)
		}
	}
}

// The planner is told what each built-in tool does, so it can give a node
// the tools its objective needs.
func TestGraphPlannerReceivesBuiltinToolSummaries(t *testing.T) {
	m, prov := configureGraphTestModel(t,
		graphPlanStep(graphNodeJSON("a", "read", []string{tools.ToolReadFile})),
		answerStep("read it"), passStep(),
	)
	m.webOn = true
	planAndApprove(t, m, "read notes")
	planner := lastUserContent(prov.requests[0])
	for _, name := range []string{tools.ToolReadFile, tools.ToolWebSearch, tools.ToolWebFetch} {
		summary, _ := tools.Summary(name)
		if !strings.Contains(planner, summary) {
			t.Errorf("planner input lacks the summary of %s:\n%s", name, planner)
		}
	}
}
