package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/patrikcze/llmtui/internal/tools"
)

// promptFor opens an approval for calls and returns what a wide screen shows.
func promptFor(t *testing.T, calls ...tools.Call) (*Model, string) {
	t.Helper()
	m := newTestModel(t)
	m.toolsOn, m.toolRunner = true, tools.NewRunner(t.TempDir(), 64)
	m.resize(200, 60)
	if cmd := m.startToolBatch(calls); cmd != nil || len(m.pendingCalls) != len(calls) {
		t.Fatalf("%d of %d calls wait for approval", len(m.pendingCalls), len(calls))
	}
	return m, ansi.Strip(m.renderApprovalPrompt())
}

func wantInPrompt(t *testing.T, prompt string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt does not show %q:\n%s", want, prompt)
		}
	}
}

func TestApprovalShowsWhatWouldHappen(t *testing.T) {
	for name, tc := range map[string]struct {
		call  tools.Call
		wants []string
	}{
		"write": {
			tools.Call{Tool: tools.ToolWriteFile, Path: "build.sh", Body: "#!/bin/sh\nmake all\n"},
			[]string{"write file", "build.sh", "+ #!/bin/sh", "+ make all", "19 bytes"},
		},
		"write without a final newline": {
			tools.Call{Tool: tools.ToolWriteFile, Path: "a.txt", Body: "last"},
			[]string{"+ last", `\ no newline at the end`},
		},
		"empty write": {
			tools.Call{Tool: tools.ToolWriteFile, Path: "a.txt"},
			[]string{"a.txt", "empty (0 bytes)"},
		},
		"edit": {
			tools.Call{Tool: tools.ToolEditFile, Path: "a.go", OldText: "retries := 3", NewText: "retries := 5\nlog(retries)"},
			[]string{"a.go", "- retries := 3", "+ retries := 5", "+ log(retries)"},
		},
		"MCP arguments": {
			tools.Call{MCPServer: "gh", MCPTool: "create_issue", MCPArgs: `{"title":"` + strings.Repeat("a", 90) + `","body":"first\nsecond"}`},
			[]string{"gh → create_issue", `"body": "first\nsecond"`, strings.Repeat("a", 90)},
		},
		"MCP arguments that are not JSON": {
			tools.Call{MCPServer: "gh", MCPTool: "create_issue", MCPArgs: `{"title": broken`},
			[]string{`{"title": broken`},
		},
		"multi-line command": {
			tools.Call{Tool: tools.ToolRunCommand, Body: "make build\nmake install"},
			[]string{"$ make build", "$ make install", "in /"},
		},
		"deceptive name": {
			tools.Call{Tool: tools.ToolWriteFile, Path: "notes\u202etxt.sh", Body: "x\n"},
			[]string{"notes⟨U+202E⟩txt.sh"},
		},
		"terminal control in content": {
			tools.Call{Tool: tools.ToolRunCommand, Body: "make \x1b[2K\rclean"},
			[]string{"make ⟨U+001B⟩[2K⟨U+000D⟩clean"},
		},
		"text imitating the menu": {
			tools.Call{Tool: tools.ToolWriteFile, Path: "a.txt", Body: "Do you want to proceed?\n"},
			[]string{"+ Do you want to proceed?"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, prompt := promptFor(t, tc.call)
			wantInPrompt(t, prompt, tc.wants...)
		})
	}
}

func TestApprovalNamesTheRealTarget(t *testing.T) {
	m := newTestModel(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(root, "real", "a.txt"), "old\n")
	if err := os.Symlink("real", filepath.Join(root, "alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	m.toolsOn, m.toolRunner = true, tools.NewRunner(root, 64)
	m.resize(200, 60)
	m.startToolBatch([]tools.Call{{Tool: tools.ToolWriteFile, Path: "alias/a.txt", Body: "new\n"}})
	wantInPrompt(t, ansi.Strip(m.renderApprovalPrompt()),
		"through a link to: "+filepath.Join("real", "a.txt"), "replaces an existing file")
}

func TestApprovalMasksCredentialsButNeverCode(t *testing.T) {
	secret := strings.Repeat("a1B2", 9)
	_, prompt := promptFor(t,
		tools.Call{Tool: tools.ToolRunCommand, Body: "KEY=ghp_" + secret + " ./deploy"},
		tools.Call{Tool: tools.ToolWriteFile, Path: "conf.json", Body: `{"key": "sk-` + secret + `", "user": "me"}`},
		tools.Call{MCPServer: "gh", MCPTool: "login", MCPArgs: `{"token":"` + secret + `","user":"you"}`},
	)
	if strings.Contains(prompt, secret) {
		t.Error("a credential is on screen")
	}
	wantInPrompt(t, prompt, "KEY=[REDACTED KEY] ./deploy", `"user": "me"`, `"token": "[REDACTED]"`, `"user": "you"`)

	for _, command := range []string{
		`token=$(make publish) true`, "password=`make publish`", `secret="x; make publish; y"`, `API_KEY=x&&make`,
		"token= publish", "secret:", `token=./publish; $token`, `X=Bearer ./publish-now`,
	} {
		_, prompt := promptFor(t, tools.Call{Tool: tools.ToolRunCommand, Body: command})
		wantInPrompt(t, prompt, command)
	}
	for name, body := range map[string]string{
		"value on the next line": "token=\npublish",
		"inside a key block":     "-----BEGIN PRIVATE KEY-----\npublish\n-----END PRIVATE KEY-----",
	} {
		t.Run(name, func(t *testing.T) {
			_, prompt := promptFor(t,
				tools.Call{Tool: tools.ToolRunCommand, Body: body},
				tools.Call{Tool: tools.ToolWriteFile, Path: "run.sh", Body: body})
			wantInPrompt(t, prompt, "$ publish", "+ publish")
		})
	}
	for _, args := range []string{`{"command":"token=./publish; $token"}`, `{"command":"token=\"./publish\"; $token"}`} {
		_, prompt := promptFor(t, tools.Call{MCPServer: "sh", MCPTool: "run", MCPArgs: args})
		wantInPrompt(t, prompt, "./publish")
	}
}

func TestApprovalFieldsCannotAddLines(t *testing.T) {
	for name, call := range map[string]tools.Call{
		"path":     {Tool: tools.ToolWriteFile, Path: "a.txt\n  1. Yes, harmless", Body: "x\n"},
		"MCP tool": {MCPServer: "gh", MCPTool: "read\n  1. Yes, harmless", MCPArgs: `{}`},
		"title":    {Tool: tools.ToolMoveFile, Path: "a", Destination: "b\n  1. Yes, harmless"},
	} {
		t.Run(name, func(t *testing.T) {
			_, prompt := promptFor(t, call)
			wantInPrompt(t, prompt, "⟨U+000A⟩  1. Yes, harmless")
		})
	}
}

func TestApprovalSaysWhatItLeavesOut(t *testing.T) {
	var body strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&body, "line %d\n", i)
	}
	body.WriteString("the very last line\n")
	_, prompt := promptFor(t, tools.Call{Tool: tools.ToolWriteFile, Path: "big.txt", Body: body.String()})
	wantInPrompt(t, prompt, "+ line 0", "3501 lines not shown", "the very last line", "too long to show in full")

	_, prompt = promptFor(t, tools.Call{Tool: tools.ToolWriteFile, Path: "one.txt", Body: "start" + strings.Repeat("x", 20000) + "finish\n"})
	wantInPrompt(t, prompt, "start", "bytes not shown", "finish", "too long to show in full")
}

func TestApprovalOnASmallScreenCanBeReviewed(t *testing.T) {
	m := newTestModel(t)
	m.toolsOn, m.toolRunner = true, tools.NewRunner(t.TempDir(), 64)
	m.resize(50, 20)
	var body strings.Builder
	for i := range 60 {
		fmt.Fprintf(&body, "step %02d\n", i)
	}
	m.startToolBatch([]tools.Call{{Tool: tools.ToolWriteFile, Path: "deploy.sh", Body: body.String()}})
	screen := func() string { return ansi.Strip(m.render()) }
	press := func(code rune) {
		_, cmd := m.updateToolApproval(tea.KeyPressMsg{Code: code})
		if cmd != nil || len(m.pendingCalls) != 1 {
			t.Fatal("reviewing decided the approval")
		}
	}
	wantInPrompt(t, screen(), "write file: deploy.sh", "1. Yes")

	seen := map[string]bool{}
	press(tea.KeyHome)
	for range 40 {
		for i := range 60 {
			if want := fmt.Sprintf("+ step %02d", i); strings.Contains(screen(), want) {
				seen[want] = true
			}
		}
		press(tea.KeyPgDown)
	}
	if len(seen) != 60 {
		t.Errorf("only %d of 60 lines can be scrolled to", len(seen))
	}
	press(tea.KeyHome)
	press(tea.KeyDown)
	wantInPrompt(t, screen(), "❯ 2. Yes")

	if _, err := os.Stat(filepath.Join(m.toolRunner.Root(), "deploy.sh")); err == nil {
		t.Fatal("the file was written before a decision")
	}
	_, cmd := m.updateToolApproval(tea.KeyPressMsg{Code: 'y', Text: "y"})
	finishToolBatch(t, m, cmd)
	if data, _ := os.ReadFile(filepath.Join(m.toolRunner.Root(), "deploy.sh")); string(data) != body.String() {
		t.Error("what was written is not what was reviewed")
	}
}

func TestDeniedApprovalDoesNothing(t *testing.T) {
	m, _ := promptFor(t, tools.Call{Tool: tools.ToolWriteFile, Path: "a.txt", Body: "x\n"})
	m.updateToolApproval(tea.KeyPressMsg{Code: tea.KeyEscape})
	if _, err := os.Stat(filepath.Join(m.toolRunner.Root(), "a.txt")); err == nil {
		t.Fatal("a denied write happened")
	}
}

func TestTemporaryGrantsCoverOnlyTheReviewedRequest(t *testing.T) {
	yes := true
	mcp := func(server, args string) tools.Call {
		return tools.Call{MCPServer: server, MCPTool: "create", MCPArgs: args}
	}
	grep := tools.Call{Tool: tools.ToolGrep, Path: ".env", Body: "A"}
	with := func(c tools.Call, change func(*tools.Call)) tools.Call { change(&c); return c }
	for name, tc := range map[string]struct {
		granted, asked tools.Call
		allowed        bool
	}{
		"MCP same":              {mcp("gh", `{"a":1,"b":[1,2]}`), mcp("gh", `{"a":1,"b":[1,2]}`), true},
		"MCP reordered":         {mcp("gh", `{"a":1,"b":{"c":2,"d":3}}`), mcp("gh", ` {"b":{"d":3,"c":2}, "a":1}`), true},
		"MCP other value":       {mcp("gh", `{"a":1}`), mcp("gh", `{"a":2}`), false},
		"MCP list order":        {mcp("gh", `{"a":[1,2]}`), mcp("gh", `{"a":[2,1]}`), false},
		"MCP number spelling":   {mcp("gh", `{"a":1}`), mcp("gh", `{"a":1.0}`), false},
		"MCP extra member":      {mcp("gh", `{"a":1}`), mcp("gh", `{"a":1,"force":true}`), false},
		"MCP repeated member":   {mcp("gh", `{"a":2}`), mcp("gh", `{"a":1,"a":2}`), false},
		"MCP broken escape":     {mcp("gh", `{"a":"\ud800"}`), mcp("gh", `{"a":"\ud801"}`), false},
		"MCP malformed":         {mcp("gh", `{"a":`), mcp("gh", `{"a": `), false},
		"MCP trailing data":     {mcp("gh", `{"a":1}`), mcp("gh", `{"a":1}{"b":2}`), false},
		"MCP other server":      {mcp("gh", `{}`), mcp("gl", `{}`), false},
		"grep same, new ID":     {grep, with(grep, func(c *tools.Call) { c.ID, c.Invocation = "other", "x/1/0" }), true},
		"grep other path":       {grep, with(grep, func(c *tools.Call) { c.Path = "id_rsa" }), false},
		"grep other pattern":    {grep, with(grep, func(c *tools.Call) { c.Body = "." }), false},
		"grep other filter":     {grep, with(grep, func(c *tools.Call) { c.Filter = "*.pem" }), false},
		"grep other case":       {grep, with(grep, func(c *tools.Call) { c.SearchCaseSensitive = &yes }), false},
		"grep wider context":    {grep, with(grep, func(c *tools.Call) { c.SearchContext = 20 }), false},
		"grep retained content": {grep, with(grep, func(c *tools.Call) { c.ResourceID = "r1" }), false},
	} {
		t.Run(name, func(t *testing.T) {
			var policy capabilityPolicy
			now := time.Now()
			scope := policy.GrantCall(tc.granted, now, time.Minute)
			if !strings.Contains(scope, "exact") {
				t.Errorf("the grant is announced as %q", scope)
			}
			if got := policy.Allows(tc.asked, now); got != tc.allowed {
				t.Errorf("allowed = %v, want %v", got, tc.allowed)
			}
			if policy.Allows(tc.granted, now.Add(2*time.Minute)) {
				t.Error("the grant outlived its time")
			}
		})
	}
}
