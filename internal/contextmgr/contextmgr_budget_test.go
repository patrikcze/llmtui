package contextmgr

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/patrikcze/llmtui/internal/provider"
)

func TestSummaryNeverExceedsItsBudget(t *testing.T) {
	many := make([]provider.Message, 200)
	for i := range many {
		many[i] = provider.Message{Role: provider.RoleUser, Content: fmt.Sprintf("note %d é", i)}
	}
	long := provider.Message{Role: provider.RoleUser, Content: strings.Repeat("Přečti soubor /srv/data/zpráva.txt ", 400)}
	for name, messages := range map[string][]provider.Message{
		"many short messages": many,
		"one long message":    {long},
		"long after others":   append(append([]provider.Message(nil), many...), long),
		"long tool exchange": {
			{Role: provider.RoleAssistant, ToolCalls: []provider.ToolCall{{ID: "1", Name: "read_file", Arguments: `{"path":"` + strings.Repeat("a/", 300) + `x"}`}}},
			{Role: provider.RoleTool, ToolCallID: "1", ToolName: "read_file", Content: long.Content},
		},
	} {
		for _, budget := range []int{1, 2, 5, 17, 60, 400} {
			out, err := HeuristicSummarizer{}.Summarize(context.Background(), SummaryInput{Messages: messages, MaxTokens: budget})
			if err != nil {
				t.Fatal(err)
			}
			if got := provider.EstimateTokens(out.Summary); got > budget {
				t.Errorf("%s: %d tokens for a budget of %d", name, got, budget)
			}
			if !utf8.ValidString(out.Summary) {
				t.Errorf("%s: a character was cut in half", name)
			}
			if budget >= 60 && out.Summary == "" {
				t.Errorf("%s: nothing kept within %d tokens", name, budget)
			}
		}
	}
}
