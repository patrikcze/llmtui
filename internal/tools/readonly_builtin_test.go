package tools

import "testing"

func TestIsReadOnlyBuiltin(t *testing.T) {
	for name, want := range map[string]bool{
		ToolReadFile: true, ToolGrep: true, ToolListDir: true,
		ToolWriteFile: false, ToolRunCommand: false, "web_search": false,
		"mcp__srv__read": false, "": false,
	} {
		if got := IsReadOnlyBuiltin(name); got != want {
			t.Errorf("IsReadOnlyBuiltin(%q) = %v, want %v", name, got, want)
		}
	}
}
