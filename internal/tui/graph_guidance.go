package tui

import (
	"slices"
	"strings"

	"github.com/patrikcze/llmtui/internal/personalapps"
	"github.com/patrikcze/llmtui/internal/tools"
)

// graphNodeToolInstructions is the tool section of a task graph node's
// system prompt. It replaces the ordinary tool guidance, which names nearly
// every tool, with guidance naming only the tools the node is offered, so a
// model is never told to use a tool the node does not have. The text depends
// only on the node and the session's tool settings, so every request of the
// node repeats it byte for byte.
func (m *Model) graphNodeToolInstructions() string {
	specs := m.eligibleToolSpecs()
	names := make([]string, 0, len(specs))
	for _, spec := range specs {
		names = append(names, spec.Name)
	}
	instructions := tools.NodeInstructions(m.toolRunner.Root(), names, m.toolsNative)

	personal := slices.ContainsFunc(names, func(name string) bool {
		return personalapps.Operation(name).Valid()
	})
	if !m.toolsNative {
		// Fenced forms of tools NodeInstructions does not document. MCP
		// forms come from the node-scoped catalog.
		if slices.Contains(names, tools.ToolSequentialThinking) {
			instructions += "\n" + tools.ThinkingInstructions
		}
		for _, form := range tools.PersonalAppsFencedForms() {
			if op, _, _ := strings.Cut(strings.TrimPrefix(form, "- "), " "); slices.Contains(names, op) {
				instructions += "\n" + form
			}
		}
		instructions += m.fencedDynamicToolInstructions()
	}
	if personal {
		// The personal-apps house rules (status first, the two-step change
		// flow, untrusted content) cover the whole tool family.
		instructions += "\n\n" + tools.PersonalAppsInstructions(m.toolsNative)
	}
	return strings.TrimSpace(instructions + "\n\n" + m.compactMCPToolCatalogInstructions())
}
