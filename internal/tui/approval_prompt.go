package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	zone "github.com/lrstanley/bubblezone/v2"

	"github.com/patrikcze/llmtui/internal/redact"
	"github.com/patrikcze/llmtui/internal/terminaltext"
	"github.com/patrikcze/llmtui/internal/tools"
)

// The approval prompt shows everything a pending call would do, not a
// description of its size: the whole command, the content written, both sides
// of an edit, and all arguments of an MCP call. It is part of the transcript
// viewport, so long content is read by scrolling. Beyond the limits below the
// middle is left out, and the prompt says so.
const (
	maxApprovalLines     = 1500
	maxApprovalLineBytes = 4000
)

// approvalDetail is one pending call prepared for review.
type approvalDetail struct {
	title  string // what kind of action
	target string // what it acts on
	notes  []string
	body   []string // content, one logical line each, with a marker column
	cut    bool     // some of the content is not shown
}

// approvalView caches the details of the pending plan. Preparing them once
// keeps rendering off the disk, and keeps what is on screen fixed until the
// decision.
type approvalView struct {
	plan    *toolBatchPlan
	details []approvalDetail
}

func (m *Model) pendingDetails() []approvalDetail {
	if m.pendingToolPlan == nil || m.approvalView.plan != m.pendingToolPlan {
		details := make([]approvalDetail, len(m.pendingCalls))
		for i, c := range m.pendingCalls {
			details[i] = m.approvalDetailFor(c)
		}
		m.approvalView = approvalView{plan: m.pendingToolPlan, details: details}
	}
	return m.approvalView.details
}

func (m *Model) approvalDetailFor(c tools.Call) approvalDetail {
	if c.MCPServer != "" {
		d := approvalDetail{title: "MCP call", target: c.MCPServer + " → " + c.MCPTool}
		d.add(" ", layOutArguments(c.MCPArgs))
		return d
	}
	switch c.Tool {
	case tools.ToolSkillLoad:
		if s, ok := m.workspaceSkillForCall(c); ok {
			return approvalDetail{
				title: "load workspace skill", target: s.Meta.Name + " (" + s.QualifiedID() + ")",
				notes: []string{"source: " + s.Path},
			}
		}
	case tools.ToolRunCommand:
		d := approvalDetail{title: "run command", target: "in " + m.toolRunner.Root()}
		d.add("$", c.Body)
		return d
	case tools.ToolWriteFile:
		d := approvalDetail{title: "write file", target: c.Path}
		m.noteTarget(&d, c.Path)
		d.notes = append(d.notes, fmt.Sprintf("new content, %d bytes:", len(c.Body)))
		if c.Body == "" {
			d.notes[len(d.notes)-1] = "new content is empty (0 bytes)"
		}
		d.addText("+", c.Body)
		return d
	case tools.ToolEditFile:
		d := approvalDetail{title: "edit file", target: c.Path}
		if c.DryRun {
			d.title = "preview edit (dry run, reads a secret file)"
		}
		m.noteTarget(&d, c.Path)
		pairs := tools.EditPairs(c)
		for i, pair := range pairs {
			if len(pairs) > 1 {
				d.body = append(d.body, fmt.Sprintf("@ replacement %d of %d", i+1, len(pairs)))
			}
			d.addText("-", pair.OldText)
			d.addText("+", pair.NewText)
		}
		return d
	case tools.ToolPersonalApps:
		header, lines := m.personalAppsApprovalLines(c)
		return approvalDetail{title: header, notes: lines}
	}
	d := approvalDetail{title: c.Describe()}
	if c.Path != "" {
		m.noteTarget(&d, c.Path)
	}
	return d
}

// noteTarget says when a path leads somewhere other than where it seems to,
// and whether something is already there.
func (m *Model) noteTarget(d *approvalDetail, path string) {
	resolved, exists, err := m.toolRunner.ResolveTarget(path)
	switch {
	case err != nil:
		d.notes = append(d.notes, "will be refused: "+err.Error())
		return
	case resolved != "":
		d.notes = append(d.notes, "through a link to: "+resolved)
	}
	if exists && d.title == "write file" {
		d.notes = append(d.notes, "replaces an existing file")
	}
}

// add appends text line by line behind a marker, so nothing in it can pass for
// a part of the prompt.
func (d *approvalDetail) add(marker, text string) {
	text = strings.TrimSuffix(text, "\n")
	for line := range strings.SplitSeq(redact.Keys(text), "\n") {
		if len(line) > maxApprovalLineBytes {
			d.cut = true
			head, _ := terminaltext.TruncateBytes(line, maxApprovalLineBytes*3/4)
			tail, _ := terminaltext.TailBytes(line, maxApprovalLineBytes/4)
			line = fmt.Sprintf("%s ⟪ %d bytes not shown ⟫ %s", head, len(line)-len(head)-len(tail), tail)
		}
		d.body = append(d.body, marker+" "+line)
	}
}

// addText adds file text, where a missing final newline is part of the change.
func (d *approvalDetail) addText(marker, text string) {
	if text == "" {
		return
	}
	d.add(marker, text)
	if !strings.HasSuffix(text, "\n") {
		d.body = append(d.body, "\\ no newline at the end")
	}
}

// bounded returns the content to draw, leaving out the middle if it is too
// long. Both ends are kept because an addition is easiest to miss at the end.
func (d approvalDetail) bounded(limit int) (lines []string, cut bool) {
	if len(d.body) <= limit {
		return d.body, d.cut
	}
	tail := limit / 3
	head := limit - tail
	lines = append(lines, d.body[:head]...)
	lines = append(lines, fmt.Sprintf("⟪ %d lines not shown ⟫", len(d.body)-limit))
	return append(lines, d.body[len(d.body)-tail:]...), true
}

// layOutArguments puts arguments one per line. Strings keep their escapes, so a
// newline inside a value stays visible as \n.
func layOutArguments(raw string) string {
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(raw), "", "  "); err != nil {
		return raw
	}
	return maskArguments(out.String())
}

var (
	plainValuePattern = regexp.MustCompile(`^[A-Za-z0-9._~+/=:@%-]+$`)
	maskPattern       = regexp.MustCompile(`\[REDACTED(?: KEY| PRIVATE KEY)?\]`)
)

// maskArguments hides credentials in the laid-out arguments of an MCP call:
// API keys, and a plain string that is the whole value of a member named like
// a credential. Anything else that looks like one, such as an assignment
// inside a longer string, may be what the call would run and stays visible.
//
// Commands and file content get redact.Keys only. There, even a plain value
// can be code: "token=" at the end of a line hides nothing about the next one,
// and a script can run what it assigned.
func maskArguments(text string) string {
	masked := redact.Secrets(text)
	if masked == text {
		return text
	}
	var b strings.Builder
	rest := text
	pieces := maskPattern.Split(masked, -1)
	marks := maskPattern.FindAllString(masked, -1)
	for i, piece := range pieces {
		at := 0
		if i > 0 && (piece != "" || i < len(pieces)-1) {
			at = indexFold(rest, piece)
		} else if i > 0 {
			at = len(rest)
		}
		if at < 0 || (i == 0 && !hasPrefixFold(rest, piece)) {
			return redact.Keys(text) // cannot tell what was hidden
		}
		if i > 0 {
			hidden := rest[:at]
			if strings.HasSuffix(pieces[i-1], `": "`) && strings.HasPrefix(piece, `"`) && plainValuePattern.MatchString(hidden) {
				b.WriteString(marks[i-1])
			} else {
				b.WriteString(hidden)
			}
		}
		b.WriteString(rest[at : at+len(piece)])
		rest = rest[at+len(piece):]
	}
	return redact.Keys(b.String() + rest)
}

// singleLine reveals text that is drawn without a marker. A line break in it
// is spelled out, or what follows would look like a line of the prompt.
func singleLine(s string) string {
	return strings.ReplaceAll(terminaltext.Reveal(s), "\n", "⟨U+000A⟩")
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func indexFold(s, substr string) int {
	for i := 0; i+len(substr) <= len(s); i++ {
		if (i == 0 || utf8.RuneStart(s[i])) && hasPrefixFold(s[i:], substr) {
			return i
		}
	}
	return -1
}

// renderApprovalPrompt draws the confirmation block, Claude-Code style: what
// would happen, then a selectable menu.
func (m *Model) renderApprovalPrompt() string {
	if m.pendingBudget {
		return m.renderBudgetPrompt()
	}
	var b strings.Builder
	text := lipgloss.NewStyle().Foreground(m.theme.Text)
	width := max(m.viewport.Width()-2, 20)
	if !m.ready {
		width = max(m.width-2, 20)
	}
	line := func(indent, s string, style lipgloss.Style) {
		s = terminaltext.Reveal(s)
		for part := range strings.SplitSeq(ansi.Hardwrap(s, max(width-len(indent), 8), true), "\n") {
			b.WriteString(style.Render(indent + part))
			b.WriteString("\n")
		}
	}

	details := m.pendingDetails()
	anyCut := false
	for _, d := range details {
		line("", singleLine("⚒ "+d.title), m.theme.BadgeWarn)
		if d.target != "" {
			line("    ", singleLine(d.target), text)
		}
		for _, note := range d.notes {
			line("    ", singleLine(note), m.theme.SystemNote)
		}
		body, cut := d.bounded(max(maxApprovalLines/len(details), 60))
		anyCut = anyCut || cut
		for _, row := range body {
			line("    ", row, text)
		}
	}

	// On a small screen the start has scrolled away by the time the menu is
	// reached, so say again what is being decided.
	if height := m.viewport.Height(); m.ready && strings.Count(b.String(), "\n")+8 > height {
		b.WriteString("\n")
		line("", "▲ scroll up (pgup) to review:", m.theme.BadgeWarn)
		for _, d := range details[:min(len(details), 5)] {
			summary := d.title
			if d.target != "" {
				summary += ": " + d.target
			}
			line("  ", ansi.Truncate(singleLine(summary), width-2, "…"), text)
		}
		if n := len(details) - 5; n > 0 {
			line("  ", fmt.Sprintf("and %d more", n), text)
		}
	}
	if anyCut {
		line("", "⚠ too long to show in full; the parts left out are marked ⟪ … not shown ⟫", m.theme.BadgeWarn)
	}
	if m.pendingRepeatsUnresolved() {
		line("", "⚠ an identical action was interrupted earlier and may already have taken effect", m.theme.BadgeWarn)
	}

	b.WriteString("\n")
	b.WriteString(text.Render("Do you want to proceed?"))
	b.WriteString("\n")
	m.writeApprovalRows(&b, []string{
		"1. Yes",
		"2. Yes, allow these exact actions for 15 minutes",
		"3. No",
	})
	b.WriteString(m.theme.HelpFooter.Render("↑/↓ select · enter confirm · esc cancels · y/a/n shortcuts · pgup/pgdn review"))
	b.WriteString("\n")
	return b.String()
}

func (m *Model) renderBudgetPrompt() string {
	var b strings.Builder
	text := lipgloss.NewStyle().Foreground(m.theme.Text)
	b.WriteString(m.theme.BadgeWarn.Render(fmt.Sprintf(
		"⚒ tool budget spent — %d round(s) used this turn (tools.max_iterations)", m.toolMaxIter())))
	b.WriteString("\n")
	b.WriteString(text.Render("  the model wants to keep going:"))
	b.WriteString("\n")
	for _, c := range m.pendingCalls {
		b.WriteString(text.Render("    " + singleLine(redact.Keys(c.Describe()))))
		b.WriteString("\n")
	}
	b.WriteString("\n")
	b.WriteString(text.Render("Continue with more tool rounds?"))
	b.WriteString("\n")
	m.writeApprovalRows(&b, []string{
		fmt.Sprintf("1. Yes, allow up to %d more rounds", m.toolMaxIter()),
		"2. No, ask for the final answer now",
	})
	b.WriteString(m.theme.HelpFooter.Render("↑/↓ select · enter confirm · esc = final answer · y/n shortcuts"))
	b.WriteString("\n")
	return b.String()
}

func (m *Model) writeApprovalRows(b *strings.Builder, rows []string) {
	for i, row := range rows {
		styled := m.theme.SystemNote.Render("  " + row)
		if i == m.approvalIdx {
			styled = m.theme.StatusValue.Render("❯ " + row)
		}
		b.WriteString(zone.Mark(approvalRowZoneID(i), styled))
		b.WriteString("\n")
	}
}

// scrollApproval moves through the content under review. These keys never
// decide anything.
func (m *Model) scrollApproval(key string) bool {
	switch key {
	case "pgup":
		m.viewport.PageUp()
	case "pgdown":
		m.viewport.PageDown()
	case "home":
		m.viewport.GotoTop()
	case "end":
		m.viewport.GotoBottom()
	default:
		return false
	}
	return true
}
