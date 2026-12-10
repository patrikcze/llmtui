package tui

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/app"
	"github.com/patrikcze/llmtui/internal/history"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/tui/components"
)

// slashCommand is one command reachable by typing "/" in the input.
type slashCommand struct {
	name     string
	aliases  []string
	usage    string
	desc     string
	category string
	hidden   bool
	// blockWhileThinking rejects the command while a reply is streaming:
	// it would mutate state the in-flight request still depends on.
	blockWhileThinking bool
	run                func(m *Model, args string) tea.Cmd
	// subs are the argument phrases Tab completes after the command name
	// ("list", "inspect <server>", "connect mail"). Literal words come
	// first; a <required> or [optional] placeholder ends the phrase.
	subs []string
	// argValues, when set, lists live values for the placeholder that
	// follows the literal phrase sub (e.g. server names after "connect").
	argValues func(m *Model, sub string) []string
}

// matches reports whether typed is a prefix of the name or any alias.
func (c slashCommand) matches(typed string) bool {
	if strings.HasPrefix(c.name, typed) {
		return true
	}
	for _, a := range c.aliases {
		if strings.HasPrefix(a, typed) {
			return true
		}
	}
	return false
}

// is reports whether name is the command's name or an alias.
func (c slashCommand) is(name string) bool {
	if c.name == name {
		return true
	}
	for _, a := range c.aliases {
		if a == name {
			return true
		}
	}
	return false
}

// Command categories, in /help display order.
var commandCategories = []string{
	"Chat", "Agent", "Provider", "Model", "Prompt", "Context", "Cache", "Memory", "Tools", "Skills", "Plugins", "RAG", "MCP", "Personal apps", "Diagnostics", "Session",
}

type modelsResultMsg struct {
	models []provider.ModelInfo
	err    error
}

type pickerKind uint8

const (
	pickerNone pickerKind = iota
	pickerModel
	pickerProvider
	pickerProfile
	pickerSkill
	pickerPlugin
	pickerAgentQuestion
	pickerHistory
	pickerTemplate
	pickerPersonalApps
	pickerEntity
)

func slashCommands() []slashCommand {
	return []slashCommand{
		// --- Chat ---
		{name: "help", usage: "/help [topic]", desc: "show keys and commands, grouped by category", category: "Chat", run: func(m *Model, args string) tea.Cmd {
			m.openModalOverlay("Help", "↑/↓ pgup/pgdn scroll · esc close", func() string { return m.helpOverlay(args) })
			return nil
		}},
		{name: "copy", usage: "/copy", desc: "copy the last reply to the clipboard", category: "Chat", run: func(m *Model, _ string) tea.Cmd {
			return m.copyLastReply()
		}},
		{name: "clear", usage: "/clear", desc: "clear the conversation", category: "Chat", blockWhileThinking: true, run: func(m *Model, _ string) tea.Cmd {
			m.resetQueue()
			m.session.Clear()
			m.resetToolOutput()
			m.resetAgentRunCards()
			m.summary = ""
			m.resetEntities()
			m.refreshViewport()
			return nil
		}},
		{name: "queue", usage: "/queue [list|edit <n>|drop <n>|clear|pause|resume]", desc: "show, edit, or drop messages queued while the model works", category: "Chat", subs: []string{"list", "edit <n>", "drop <n>", "clear", "pause", "resume"}, run: cmdQueue},
		{name: "retry", usage: "/retry", desc: "retry the last user message", category: "Chat", run: func(m *Model, _ string) tea.Cmd {
			return m.retryLast()
		}},
		{name: "quit", aliases: []string{"exit"}, usage: "/quit", desc: "save session and exit llmtui", category: "Chat", run: func(m *Model, _ string) tea.Cmd {
			return m.quit()
		}},

		// --- Agent ---
		{name: "agent", usage: "/agent [on|off|status|cancel|resume [run-id]]", desc: "bounded multi-cycle mode with fresh verification", category: "Agent", subs: []string{"on", "off", "status", "cancel", "resume [run-id]"}, run: cmdAgent},

		{name: "graph", usage: "/graph [status|on|off|plan <task>|approve <digest>|cancel|resume [id]]", desc: "run a task as a verified, approved graph of steps", category: "Agent", subs: []string{"status", "on", "off", "plan <task>", "approve <digest>", "cancel", "resume [id]"}, run: cmdGraph},

		// --- Provider ---
		{name: "provider", usage: "/provider [list|switch <name>]", desc: "show or switch the active provider", category: "Provider", blockWhileThinking: true, subs: []string{"list", "switch <name>"}, argValues: providerArgValues, run: cmdProvider},
		{name: "providers", usage: "/providers", desc: "list configured providers", category: "Provider", run: func(m *Model, _ string) tea.Cmd {
			return m.openProvidersPicker()
		}},

		// --- Model ---
		{name: "models", usage: "/models", desc: "list models on the current provider (queried fresh each time)", category: "Model", run: func(m *Model, _ string) tea.Cmd {
			prov := m.prov
			return func() tea.Msg {
				models, err := prov.ListModels(context.Background())
				return modelsResultMsg{models: models, err: err}
			}
		}},
		{name: "model", usage: "/model <id>", desc: "switch to a different model", category: "Model", blockWhileThinking: true, run: func(m *Model, args string) tea.Cmd {
			if args == "" {
				m.errText = "usage: /model <id> (see /models)"
				m.refreshViewport()
				return nil
			}
			m.setModel(args)
			return m.probeContextCapacityCmd()
		}},
		{name: "profile", usage: "/profile [list|auto|set <name>|inspect]", desc: "model profiles: context window, temperature, style", category: "Model", subs: []string{"list", "auto", "set <name>", "inspect"}, argValues: profileArgValues, run: cmdProfile},
		{name: "think", usage: "/think [auto|on|off|low|medium|high|status]", desc: "reasoning mode or GPT-OSS effort", category: "Model", blockWhileThinking: true, subs: []string{"auto", "on", "off", "low", "medium", "high", "status"}, run: cmdThink},
		{name: "thoughts", aliases: []string{"thinking"}, usage: "/thoughts [show|hide|toggle|status]", desc: "show or hide captured reasoning without changing model behavior", category: "Model", subs: []string{"show", "hide", "toggle", "status"}, run: cmdThoughts},
		{name: "math", usage: "/math [on|off|toggle|status]", desc: "render LaTeX math in Markdown answers as terminal Unicode (display only)", category: "Model", subs: []string{"on", "off", "toggle", "status"}, run: cmdMath},

		// --- Prompt ---
		{name: "prompt", usage: "/prompt [preview|raw|composed|mode <m>]", desc: "inspect and configure prompt composition", category: "Prompt", subs: []string{"preview", "raw", "composed", "mode", "mode minimal", "mode balanced", "mode coding", "mode strict"}, run: cmdPrompt},
		{name: "template", usage: "/template [list|use <name>|clear|inspect <name>]", desc: "reusable conversation templates", category: "Prompt", subs: []string{"list", "use <name>", "clear", "inspect <name>"}, run: cmdTemplate},

		// --- Context ---
		{name: "context", usage: "/context [status|summary|summarize|compact|rebuild|preview|refresh|clear-summary|strategy <s>]", desc: "inspect and safely manage context", category: "Context", subs: []string{"status", "summary", "summarize", "compact", "rebuild", "preview", "refresh", "clear-summary", "strategy", "strategy none", "strategy truncate", "strategy summarize", "strategy auto"}, run: cmdContext},
		{name: "compact", usage: "/compact", desc: "summarize older messages now to free up context (alias for /context summarize)", category: "Context", run: func(m *Model, _ string) tea.Cmd {
			return cmdContext(m, "summarize")
		}},

		// --- Cache ---
		{name: "cache", usage: "/cache [stats|clear|on|off]", desc: "local response cache", category: "Cache", subs: []string{"stats", "clear", "on", "off"}, run: cmdCache},

		// --- Memory ---
		{
			name: "memory", usage: "/memory [on|off|add|list|status|inspect|remove|search|explain]",
			desc: "typed local memory (opt-in)", category: "Memory", subs: []string{"on", "off", "add <text>", "list [user|project|episode|run]", "status", "inspect <id>", "remove <id>", "search <query>", "explain <query>"}, run: cmdMemory,
		},

		// --- Tools ---
		{name: "tools", usage: "/tools [on|off|ask|auto|output|status|list|inspect <name>|check <cmd>]", desc: "workspace tools: enable/disable, list capabilities, inspect one tool, or classify a command", category: "Tools", blockWhileThinking: true, subs: []string{"on", "off", "ask", "auto", "output", "status", "list", "inspect <name>", "check <command>"}, run: cmdTools},
		{name: "web", usage: "/web [on|off|status]", desc: "let the model search the web and fetch pages (web_fetch asks per URL)", category: "Tools", blockWhileThinking: true, subs: []string{"on", "off", "status"}, run: cmdWeb},

		// --- Skills ---
		{name: "skills", aliases: []string{"skill"}, usage: "/skills [status|list|active|inspect <id>|use <id> [--scope run|session]|disable <id>|reload|paths]", desc: "discover, inspect and activate task-specific agent skills (instructions, never permissions)", category: "Skills", blockWhileThinking: true, subs: []string{"status", "list", "active", "inspect <id>", "use <id>", "disable <id>", "reload", "paths"}, argValues: skillArgValues, run: cmdSkills},

		// --- Plugins ---
		{name: "plugins", aliases: []string{"plugin"}, usage: "/plugins [status|list|inspect <id>|enable <id>|disable <id>|reload|paths]", desc: "manage local declarative plugin packages that contribute skills", category: "Plugins", blockWhileThinking: true, subs: []string{"status", "list", "inspect <id>", "enable <id>", "disable <id>", "reload", "paths"}, argValues: pluginArgValues, run: cmdPlugins},

		// --- RAG ---
		{name: "rag", usage: "/rag [status|index|search <q>|sources|clear|on|off]", desc: "optional local workspace index and keyword retrieval (off by default)", category: "RAG", blockWhileThinking: true, subs: []string{"status", "index", "search <query>", "sources", "clear", "on", "off"}, run: cmdRag},

		// --- MCP ---
		{name: "mcp", usage: "/mcp [status|list|tools|inspect <s>|enable <s>|connect <s>|disconnect <s>|disable <s>]", desc: "optional Model Context Protocol servers over stdio (off by default; connect launches the server)", category: "MCP", blockWhileThinking: true, subs: []string{"status", "list", "tools", "inspect <server>", "enable <server>", "connect <server>", "disconnect <server>", "disable <server>"}, argValues: mcpArgValues, run: cmdMcp},

		// --- Personal apps ---
		{name: "personal-apps", usage: "/personal-apps [status|connect mail|calendar|disconnect mail|calendar]", desc: "optional Apple Mail/Calendar integration (off by default; connect is a human decision, never the model's)", category: "Personal apps", blockWhileThinking: true, subs: []string{"status", "connect mail", "connect calendar", "disconnect mail", "disconnect calendar"}, run: cmdPersonalApps},

		// --- Diagnostics ---
		{name: "doctor", usage: "/doctor [provider [name]|mcp|personal-apps]", desc: "provider, model, MCP, and personal-app diagnostics", category: "Diagnostics", subs: []string{"provider [name]", "mcp", "personal-apps"}, argValues: providerArgValues, run: cmdDoctor},
		{name: "debug", usage: "/debug [on|off|last|tool-calls [test]]", desc: "debug drawer; inspect or probe native tool calls", category: "Diagnostics", subs: []string{"on", "off", "last", "tool-calls", "tool-calls test"}, run: cmdDebug},
		{name: "entities", usage: "/entities [status|list|inspect <id>]", desc: "inspect ephemeral runtime entity references", category: "Diagnostics", subs: []string{"status", "list", "inspect <id>"}, run: cmdEntities},
		{name: "keys", usage: "/keys [raw]", desc: "interactive key inspector (debug shift+enter)", category: "Diagnostics", subs: []string{"raw", "help"}, run: cmdKeys},
		{name: "config", usage: "/config [path|show|reload]", desc: "show or reload configuration (secrets redacted)", category: "Diagnostics", subs: []string{"path", "show", "reload"}, run: cmdConfig},

		// --- Session ---
		{name: "usage", usage: "/usage [session|last|reset|export]", desc: "usage dashboard: charts, models, cache, streaks", category: "Session", subs: []string{"session", "last", "reset", "export"}, run: cmdUsage},
		{name: "stats", usage: "/stats", desc: "per-exchange session statistics", category: "Session", run: func(m *Model, _ string) tea.Cmd {
			m.openModalOverlay("Session statistics", scrollHint, func() string { return m.statsOverlay() })
			return nil
		}},
		{name: "save", usage: "/save", desc: "save this session to the history directory", category: "Session", run: func(m *Model, _ string) tea.Cmd {
			m.saveWithNotice()
			return nil
		}},
		{name: "history", usage: "/history [load <name>|save|search <q>|export md|json|clear]", desc: "saved sessions: list, load, search, export", category: "Session", subs: []string{"load <name>", "save", "search <query>", "export markdown", "export json", "clear"}, run: cmdHistory},
	}
}

// graphSafeCommands are the commands that cannot change the conversation,
// provider, tools or run underneath a task graph. /agent allows only status
// and cancel there.
var graphSafeCommands = map[string]bool{
	"graph": true, "agent": true, "help": true, "status": true, "context": true,
	"debug": true, "stats": true, "queue": true, "quit": true,
}

// runSlashCommand executes the typed (or popup-selected) command.
func (m *Model) runSlashCommand() tea.Cmd {
	val := strings.TrimSpace(m.input.Value())
	name, args, _ := strings.Cut(strings.TrimPrefix(val, "/"), " ")
	args = strings.TrimSpace(args)

	// A highlighted suggestion completes a partially typed name, but an
	// exactly typed command always runs itself ("/model" is not "/models").
	if len(m.suggest.sugs) > 0 && !m.suggest.sugs[m.suggest.sugIdx].is(name) {
		exact := false
		for _, c := range slashCommands() {
			if c.is(name) {
				exact = true
				break
			}
		}
		if !exact {
			name = m.suggest.sugs[m.suggest.sugIdx].name
		}
	}

	// Record what the user actually typed (e.g. "/agent off") for Up/Down
	// recall, before the box is cleared. Re-submitting a recalled command
	// re-runs this same path, so suggestion resolution still applies.
	m.composerHistory.record(val)

	m.input.Reset()
	m.updateSuggestions()
	m.syncInputHeight()

	for _, c := range slashCommands() {
		if c.is(name) {
			if m.graph.active() && !graphSafeCommands[c.name] {
				m.errText = fmt.Sprintf("/%s is unavailable while a task graph runs — /graph cancel stops it", c.name)
				m.refreshViewport()
				return nil
			}
			if m.busy() && c.blockWhileThinking {
				m.errText = fmt.Sprintf("/%s is unavailable while work is in progress — esc to stop it first", c.name)
				m.refreshViewport()
				return nil
			}
			m.errText = ""
			return c.run(m, args)
		}
	}
	m.errText = fmt.Sprintf("unknown command /%s — try /help", name)
	m.refreshViewport()
	return nil
}

// splitArgs returns the first argument word and the remaining text.
func splitArgs(args string) (first, rest string) {
	first, rest, _ = strings.Cut(strings.TrimSpace(args), " ")
	return first, strings.TrimSpace(rest)
}

func (m *Model) switchProvider(name string) tea.Cmd {
	if name == "" {
		m.errText = "usage: /provider <name> (see /providers)"
		m.refreshViewport()
		return nil
	}
	name = m.cfg.ProviderName(name)
	pc, ok := m.cfg.Providers[name]
	if !ok {
		m.errText = fmt.Sprintf("provider %q is not configured (see /providers)", name)
		m.refreshViewport()
		return nil
	}
	prov, err := app.BuildProvider(name, pc, m.cfg.Network)
	if err != nil {
		m.errText = err.Error()
		m.refreshViewport()
		return nil
	}
	// Release the outgoing provider's resources (e.g. an embedded runtime's
	// loaded model) off the Update goroutine; Close cancels any in-flight
	// generation itself and is idempotent.
	old := m.prov
	oldName := old.Name()
	closeOld := func() tea.Msg {
		return providerClosedMsg{provider: oldName, err: provider.CloseProvider(old)}
	}
	m.prov = prov
	m.contextCapacity, m.contextCapacityModel = provider.ContextCapacity{}, ""
	// Keep the config's notion of the active provider in sync, so cache keys,
	// error messages, and /doctor resolve this provider's settings. The
	// base-url/api-key overrides belonged to the launch-time provider.
	m.cfg.Provider = name
	m.cfg.BaseURL = ""
	m.cfg.APIKey = ""
	if pc.ModelPath != "" {
		m.model = pc.ModelPath
	} else if pc.DefaultModel != "" {
		m.model = pc.DefaultModel
	}
	m.resetNativeToolMode()
	m.demoMode = false
	m.connected = false
	m.notice = fmt.Sprintf("switched to %s (%s)", name, m.model)
	return tea.Batch(closeOld, m.checkHealth(false))
}

// openOverlay shows scrollable content in the viewport area until Esc.
// render is retained and re-invoked by resize() so overlay content reflows
// to the new width instead of staying stale at whatever width it was opened
// at. render must only reformat state the model already holds — it must not
// perform new I/O (re-reading files, re-querying a provider/MCP server) on
// every resize; overlay builders that fetch data do so once, at open time,
// same as before this existed.
func (m *Model) openOverlay(render func() string) {
	m.clearPicker()
	m.dropModal()
	m.overlayOpen = true
	m.overlayRender = render
	m.viewport.SetContent(render())
	m.viewport.GotoTop()
}

func (m *Model) closeOverlay() {
	m.overlayOpen = false
	m.overlayRender = nil
	m.usageState.active = false
	m.clearPicker()
	m.dropModal()
	m.refreshViewport()
}

func (m *Model) clearPicker() {
	m.picker.pickerKind = pickerNone
	m.picker.pickerItems = []string{}
	m.picker.pickerModels = []provider.ModelInfo{}
	m.picker.pickerIdx = 0
	m.picker.pickerHeader = ""
	m.picker.historyMetas, m.picker.historyErr, m.picker.entityViews = nil, "", nil
}

func (m *Model) setModel(id string) {
	m.model = id
	m.contextCapacity = provider.ContextCapacity{}
	m.contextCapacityModel = ""
	m.resetNativeToolMode()
	m.notice = "model set to " + id
}

func (m *Model) openModelsPicker(models []provider.ModelInfo) {
	m.picker.pickerKind = pickerModel
	m.picker.pickerModels = append([]provider.ModelInfo{}, models...)
	m.picker.pickerItems = make([]string, 0, len(models))
	for _, model := range models {
		m.picker.pickerItems = append(m.picker.pickerItems, model.ID)
	}
	m.picker.pickerIdx = selectedIndex(m.picker.pickerItems, m.model)
	m.overlayOpen = true
	m.renderPicker()
}

func (m *Model) openProvidersPicker() tea.Cmd {
	m.picker.pickerKind = pickerProvider
	m.picker.pickerItems = make([]string, 0, len(m.cfg.Providers))
	for name := range m.cfg.Providers {
		m.picker.pickerItems = append(m.picker.pickerItems, name)
	}
	sort.Strings(m.picker.pickerItems)
	m.picker.pickerIdx = selectedIndex(m.picker.pickerItems, m.prov.Name())
	m.overlayOpen = true
	probe := m.startProviderProbes()
	m.renderPicker()
	return probe
}

func (m *Model) openProfilesPicker() {
	m.picker.pickerKind = pickerProfile
	m.picker.pickerItems = make([]string, 0, len(m.profiles))
	for _, profile := range m.profiles {
		m.picker.pickerItems = append(m.picker.pickerItems, profile.Name)
	}

	selected := m.profileMode
	if selected == "" || selected == "auto" {
		active, _ := m.activeProfile()
		selected = active.Name
	}
	m.picker.pickerIdx = selectedIndex(m.picker.pickerItems, selected)
	m.overlayOpen = true
	m.renderPicker()
}

func selectedIndex(items []string, selected string) int {
	for i, item := range items {
		if item == selected {
			return i
		}
	}
	return 0
}

// pickerHeaderLines is how many lines precede the first item row in each
// picker kind's overlay body (title + blank line, plus an optional column
// header and/or a picker-specific prompt line + blank). It must track each
// pickerXxxOverlay function's preamble: renderPicker uses it to compute
// which line holds the selected row, so keeping the selection visible on
// navigation depends on it staying accurate.
var pickerHeaderLines = map[pickerKind]int{
	pickerModel:         2,
	pickerProvider:      2,
	pickerProfile:       2,
	pickerSkill:         2,
	pickerPlugin:        2,
	pickerAgentQuestion: 4,
	pickerHistory:       2,
	pickerTemplate:      2,
	pickerPersonalApps:  2,
	pickerEntity:        2,
}

// renderPicker rebuilds the picker overlay and scrolls just enough to keep
// the selected row in view — both on first open (the active item may not be
// index 0) and on every arrow-key navigation. It previously called
// GotoTop() unconditionally after every render, which reset a large list's
// scroll position back to the top on every keypress and could leave the
// selection entirely off-screen.
func (m *Model) renderPicker() {
	if title, hint, ok := m.pickerModalTitle(); ok {
		m.ensureModal(title, hint)
	} else {
		m.dropModal()
	}
	var content string
	switch m.picker.pickerKind {
	case pickerModel:
		content = m.modelsOverlay(m.picker.pickerModels)
	case pickerProvider:
		content = m.providersOverlay()
	case pickerProfile:
		content = m.profileListOverlay()
	case pickerSkill:
		content = m.skillsPickerOverlay()
	case pickerPlugin:
		content = m.pluginsPickerOverlay()
	case pickerAgentQuestion:
		content = m.agentQuestionPickerOverlay()
	case pickerHistory:
		content = m.historyPickerOverlay()
	case pickerTemplate:
		content = m.templatePickerOverlay()
	case pickerPersonalApps:
		content = m.personalAppsPickerOverlay()
	case pickerEntity:
		content = m.entitiesPickerOverlay()
	}
	m.viewport.SetContent(content)
	m.fitModalHeight(content)
	if header, ok := pickerHeaderLines[m.picker.pickerKind]; ok {
		m.viewport.EnsureVisible(header+m.picker.pickerIdx, 0, 0)
	} else {
		m.viewport.GotoTop()
	}
}

func (m *Model) helpOverlay(topic string) string {
	var b strings.Builder
	title := "llmtui help"
	if topic != "" {
		title += " — " + topic
	}
	b.WriteString(m.theme.Badge.Render(title) + "\n\n")

	topic = strings.ToLower(strings.TrimSpace(topic))
	if topic == "" {
		b.WriteString(m.theme.UserLabel.Render("keyboard") + "\n")
		keys := [][2]string{
			{"enter", "send message / run command · queues it while the model works"},
			{"shift+↵", "newline (iTerm2, VS Code, WezTerm, Ghostty, …; check /keys)"},
			{"\\ + ↵", "newline — trailing backslash continues the line"},
			{"ctrl+j", "insert newline (works everywhere)"},
			{"ctrl+s", "save session to history"},
			{"ctrl+y", "copy last reply to clipboard"},
			{"ctrl+o", "toggle text-selection mode (release mouse)"},
			{"ctrl+v", "paste image from clipboard (vision models)"},
			{"ctrl+x", "remove last pasted image"},
			{"ctrl+u", "clear the whole prompt box"},
			{"f6", "toggle keyboard transcript navigation (↑/↓/pgup/pgdn/home/end)"},
			{"esc", "stop generation · close this overlay"},
			{"ctrl+l", "clear conversation"},
			{"↑/↓", "recall submitted input (empty composer) · scroll command suggestions · multiline cursor"},
			{"↑", "on an empty composer with queued messages: edit the last queued one"},
			{"tab", "complete the selected command or subcommand (/mcp l → /mcp list)"},
			{"ctrl+c", "press twice to quit (first stops/clears)"},
		}
		for _, k := range keys {
			fmt.Fprintf(&b, "  %s  %s\n",
				m.theme.StatusValue.Render(fmt.Sprintf("%-8s", k[0])),
				m.theme.StatusBar.Render(k[1]))
		}
		b.WriteString("\n")
	}

	// Commands grouped by category; a topic filters to matching
	// category or command names.
	byCategory := map[string][]slashCommand{}
	for _, c := range slashCommands() {
		if c.hidden {
			continue
		}
		if topic != "" && !strings.EqualFold(c.category, topic) && !c.matches(topic) {
			continue
		}
		byCategory[c.category] = append(byCategory[c.category], c)
	}
	for _, cat := range commandCategories {
		cmds := byCategory[cat]
		if len(cmds) == 0 {
			continue
		}
		b.WriteString(m.theme.UserLabel.Render(strings.ToLower(cat)) + "\n")
		for _, c := range cmds {
			usage := c.usage
			if len(c.aliases) > 0 {
				usage += "  (alias: /" + strings.Join(c.aliases, ", /") + ")"
			}
			fmt.Fprintf(&b, "  %s  %s\n",
				m.theme.StatusValue.Render(fmt.Sprintf("%-44s", usage)),
				m.theme.StatusBar.Render(c.desc))
		}
		b.WriteString("\n")
	}

	b.WriteString(m.theme.SystemNote.Render("esc to close · /help <category> to filter"))
	return b.String()
}

func (m *Model) statsOverlay() string {
	var b strings.Builder
	b.WriteString(m.theme.Badge.Render("session statistics") + "\n\n")

	if len(m.session.Stats) == 0 {
		b.WriteString(m.theme.SystemNote.Render("no completed exchanges yet") + "\n")
	} else {
		b.WriteString(m.theme.StatusBar.Render("  #   prompt   reply   total   time     tok/s") + "\n")
		for i, st := range m.session.Stats {
			est := " "
			if st.Usage.Estimated {
				est = "~"
			}
			b.WriteString(m.theme.StatusValue.Render(fmt.Sprintf("  %-3d %-8d %-7d %-6d%s %-8s %.1f",
				i+1, st.Usage.PromptTokens, st.Usage.CompletionTokens, st.Usage.TotalTokens, est,
				st.Duration.Round(10*time.Millisecond), st.TokensPerSec)) + "\n")
		}
		b.WriteString("\n")
		total := fmt.Sprintf("total  prompt %d%s · reply %d · %d tokens",
			m.session.TotalPromptTokens,
			reusedTotalNote(m.session.TotalCachedPromptTokens, m.session.CachedPromptRequests, len(m.session.Stats)),
			m.session.TotalCompletionTokens, m.session.TotalTokens())
		if m.session.AnyEstimated {
			total += "  (~ = estimated)"
		}
		b.WriteString(m.theme.UserLabel.Render(total) + "\n")
	}

	// All-time totals from the persistent usage log.
	if m.historyDir != "" {
		if records, err := history.ReadUsage(m.historyDir); err == nil && len(records) > 0 {
			prompt, reply := 0, 0
			for _, r := range records {
				prompt += r.PromptTokens
				reply += r.CompletionTokens
			}
			b.WriteString("\n" + m.theme.UserLabel.Render("all time") + "\n")
			fmt.Fprintf(&b, "  %s\n", m.theme.StatusValue.Render(fmt.Sprintf(
				"%d requests · prompt %d · reply %d · %d tokens",
				len(records), prompt, reply, prompt+reply)))
			days := history.AggregateByDay(records)
			totals := make([]int, len(days))
			for i, d := range days {
				totals[i] = d.TotalTokens()
			}
			b.WriteString("  " + m.theme.ChartBar.Render(components.Sparkline(totals, 40, false)) +
				m.theme.StatusBar.Render("  tokens/day") + "\n")
		}
	}

	return m.overlayFooter(&b)
}
