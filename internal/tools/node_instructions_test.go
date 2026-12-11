package tools

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

// Ordinary chat keeps its tool guidance byte for byte: providers reuse the
// cached prompt prefix, and a graph-only change must not move it. The
// digests were taken before node-scoped guidance existed.
func TestOrdinaryToolInstructionsUnchanged(t *testing.T) {
	want := map[string]string{
		"native web=false":  "505a5519d124c190c8b177f37a3707d8d000a8a7091be2239373758c13a0eb73",
		"fenced web=false":  "0300b7ab4f9ad47a936971d120893daa29cd79a0e4c03cc4618c2a23ae523f0a",
		"native web=true":   "3a591b24f4ddfd0a1e042bbf8bf7b3e917c9f7ea9516a5cd09eb39e35bd09e21",
		"fenced web=true":   "a84e0e450c4e17eff2e5fa70302b7fd842c65aef44375eecc6bb0581aa22f494",
		"spec web_search":   "2c16772eaa03105d04a080016f2b291b932a0fe12ed1cf3b744d9911edf70e35",
		"spec web_fetch":    "069078f1cad4c01a6b3ca45e958b68ebca12408e66f5b2bade8ee7a986fdb5dc",
		"spec web_research": "be944c83757b8873b15782c1b1d35d518a36030ea3f12feafbf1a43f6b0def98",
	}
	got := map[string]string{}
	for _, web := range []bool{false, true} {
		got[fmt.Sprintf("native web=%v", web)] = fmt.Sprintf("%x", sha256.Sum256([]byte(NativeInstructions("/w", web))))
		got[fmt.Sprintf("fenced web=%v", web)] = fmt.Sprintf("%x", sha256.Sum256([]byte(Instructions("/w", web))))
	}
	for _, s := range WebSpecs() {
		got["spec "+s.Name] = fmt.Sprintf("%x", sha256.Sum256([]byte(s.Description)))
	}
	for key, digest := range want {
		if got[key] != digest {
			t.Errorf("%s changed: digest %s, want %s", key, got[key], digest)
		}
	}
}

// A task graph node is offered only its plan's tools. Its guidance must not
// name any other tool, or a small model follows the text and asks for a tool
// the controller then refuses.
func TestNodeInstructionsNameOnlyTheNodeTools(t *testing.T) {
	every := []string{
		ToolListDir, ToolDirectoryTree, ToolGlob, ToolGrep, ToolGetFileInfo, ToolReadFile, ToolReadMultipleFiles,
		ToolEditFile, ToolWriteFile, ToolCreateDirectory, ToolMoveFile, ToolRunCommand, ToolAskUser, ToolLocalContext,
		ToolWebSearch, ToolWebFetch, ToolWebResearch,
	}
	cases := []struct {
		name  string
		tools []string
	}{
		{"search only", []string{ToolWebSearch}},
		{"fetch only", []string{ToolWebFetch}},
		{"search and fetch", []string{ToolWebSearch, ToolWebFetch}},
		{"research only", []string{ToolWebResearch}},
		{"read only", []string{ToolReadFile, ToolGlob}},
		{"write", []string{ToolReadFile, ToolWriteFile}},
		{"time", []string{ToolLocalContext}},
	}
	for _, tc := range cases {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s native=%v", tc.name, native), func(t *testing.T) {
				text := NodeInstructions("/w", tc.tools, native)
				for _, name := range every {
					offered := false
					for _, own := range tc.tools {
						offered = offered || own == name
					}
					if mentioned := mentionsTool(text, name); mentioned != offered {
						t.Errorf("tool %s: mentioned=%v, offered=%v\n%s", name, mentioned, offered, text)
					}
				}
				if !strings.Contains(text, "one step of an approved task plan") {
					t.Errorf("guidance does not say it is one step of a plan:\n%s", text)
				}
			})
		}
	}
}

// The fenced protocol learns each tool's arguments only from this text, so
// a node's own tools keep their full forms.
func TestFencedNodeInstructionsKeepTheNodeToolForms(t *testing.T) {
	text := NodeInstructions("/w", []string{ToolReadFile, ToolWebFetch}, false)
	for _, form := range []string{"- read_file <path> —", "- web_fetch <url> —", `info string is "tool <name> [path]"`, ResultsPrefix} {
		if !strings.Contains(text, form) {
			t.Errorf("fenced node guidance lacks %q:\n%s", form, text)
		}
	}
}

func TestNodeInstructionsWithoutTools(t *testing.T) {
	for _, native := range []bool{true, false} {
		text := NodeInstructions("/w", nil, native)
		if !strings.Contains(text, "has no tools") || strings.Contains(text, "tool <name>") {
			t.Errorf("native=%v: guidance for a tool-free step:\n%s", native, text)
		}
	}
}

// Inside a node, no tool description may point at a tool the node lacks.
// A description naming only the node's own tools is kept as it is.
func TestNodeSpecDescriptionsNameNoMissingTool(t *testing.T) {
	for _, spec := range append(Specs(), WebSpecs()...) {
		switch spec.Name {
		case ToolAskUser, ToolSearch, ToolSkillLoad, ToolGetEntityDetails:
			continue // never offered to a graph node
		}
		own := []string{spec.Name}
		desc, _ := NodeSpecDescription(spec.Name, spec.Description, own)
		for _, other := range knownToolNames {
			if other != spec.Name && mentionsTool(desc, other) {
				t.Errorf("node description of %s names %s: %q", spec.Name, other, desc)
			}
		}
	}
	search := WebSpecs()[0]
	both := []string{ToolWebSearch, ToolWebFetch, ToolWebResearch}
	if desc, replaced := NodeSpecDescription(search.Name, search.Description, both); replaced || desc != search.Description {
		t.Errorf("web_search lost its description in a node that has every tool it names: %q", desc)
	}
}

// Summary gives every built-in tool a one-line description that names no
// other tool, for node guidance and the graph planner.
func TestToolSummariesNameNoOtherTool(t *testing.T) {
	names := []string{
		ToolListDir, ToolDirectoryTree, ToolGlob, ToolGrep, ToolGetFileInfo, ToolReadFile, ToolReadMultipleFiles,
		ToolEditFile, ToolWriteFile, ToolCreateDirectory, ToolMoveFile, ToolRunCommand, ToolLocalContext,
		ToolWebSearch, ToolWebFetch, ToolWebResearch,
	}
	for _, name := range names {
		summary, ok := Summary(name)
		if !ok || summary == "" {
			t.Errorf("no summary for %s", name)
			continue
		}
		for _, other := range names {
			if other != name && mentionsTool(summary, other) {
				t.Errorf("summary of %s names %s: %q", name, other, summary)
			}
		}
	}
	if _, ok := Summary("mcp__server__tool"); ok {
		t.Error("an MCP tool got a built-in summary")
	}
}
