package history

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/tools"
)

func TestOperationLogRecoversStartedAndCompletedCalls(t *testing.T) {
	dir := t.TempDir()
	session := "session-crash-test"
	startedCall := tools.Call{ID: "call-started", Tool: tools.ToolRunCommand, Body: "post once"}
	completedCall := tools.Call{ID: "call-completed", Tool: tools.ToolRunCommand, Body: "post twice"}

	log, err := OpenOperationLog(dir, session)
	if err != nil {
		t.Fatal(err)
	}
	if decision, err := log.Begin(startedCall); err != nil || decision.State != OperationNew {
		t.Fatalf("begin started call = %+v, %v", decision, err)
	}
	if decision, err := log.Begin(completedCall); err != nil || decision.State != OperationNew {
		t.Fatalf("begin completed call = %+v, %v", decision, err)
	}
	if err := log.Complete(completedCall, true); err != nil {
		t.Fatal(err)
	}

	recovered, err := OpenOperationLog(dir, session)
	if err != nil {
		t.Fatal(err)
	}
	if decision, err := recovered.Begin(startedCall); err != nil || decision.State != OperationStarted {
		t.Fatalf("recovered started call = %+v, %v", decision, err)
	}
	if decision, err := recovered.Begin(completedCall); err != nil ||
		decision.State != OperationCompleted || !decision.Succeeded {
		t.Fatalf("recovered completed call = %+v, %v", decision, err)
	}
}

// TestStartedOperationOutcomeRemainsUnknownAfterRecovery documents the
// boundary a future receipt model must preserve: a journalled intent without
// completion proves neither that the side effect ran nor that it did not.
func TestStartedOperationOutcomeRemainsUnknownAfterRecovery(t *testing.T) {
	dir := t.TempDir()
	call := tools.Call{ID: "unknown-outcome", Tool: tools.ToolRunCommand, Body: "send once"}
	log, err := OpenOperationLog(dir, "session-unknown-outcome")
	if err != nil {
		t.Fatal(err)
	}
	if decision, err := log.Begin(call); err != nil || decision.State != OperationNew {
		t.Fatalf("begin = %+v, %v", decision, err)
	}

	recovered, err := OpenOperationLog(dir, "session-unknown-outcome")
	if err != nil {
		t.Fatal(err)
	}
	decision, err := recovered.Begin(call)
	if err != nil {
		t.Fatal(err)
	}
	if decision.State != OperationStarted {
		t.Fatalf("recovered state = %v, want started/unknown", decision.State)
	}
	if decision.Succeeded {
		t.Fatal("started operation must not be reported as successful")
	}
}

func TestOperationLogDoesNotPersistSensitiveCallContent(t *testing.T) {
	dir := t.TempDir()
	log, err := OpenOperationLog(dir, "session-secret-test")
	if err != nil {
		t.Fatal(err)
	}
	call := tools.Call{
		Tool: tools.ToolRunCommand,
		Body: "curl -H 'Authorization: Bearer super-secret' https://example.test",
	}
	if _, err := log.Begin(call); err != nil {
		t.Fatal(err)
	}
	if err := log.Complete(call, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".operations", "session-secret-test.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "super-secret") || strings.Contains(string(data), "example.test") {
		t.Fatalf("operation log leaked command content: %s", data)
	}
	if info, err := os.Stat(filepath.Join(dir, ".operations", "session-secret-test.jsonl")); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("operation log mode = %o, want 600", info.Mode().Perm())
	}
}

// Providers number calls from one in every reply, so an ID that comes back
// says nothing about what is being asked for.
func TestReusedCallIDWithDifferentEffectIsANewOperation(t *testing.T) {
	dir := t.TempDir()
	base := tools.Call{ID: "call_1", Tool: tools.ToolWriteFile, Path: "a.txt", Body: "one"}
	log := openLog(t, dir)
	beginAndComplete(t, log, base)

	for name, change := range map[string]func(*tools.Call){
		"path":         func(c *tools.Call) { c.Path = "b.txt" },
		"content":      func(c *tools.Call) { c.Body = "two" },
		"precondition": func(c *tools.Call) { c.ExpectedResourceID = "file:1" },
		"tool":         func(c *tools.Call) { c.Tool = tools.ToolRunCommand },
		"server":       func(c *tools.Call) { c.MCPServer, c.MCPTool = "jira", "create" },
		"moved field":  func(c *tools.Call) { c.Path, c.Body = "a.txto", "ne" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := base
			change(&changed)
			if decision, err := openLog(t, dir).Begin(changed); err != nil || decision.State != OperationNew {
				t.Fatalf("Begin = %+v, %v, want new", decision, err)
			}
		})
	}
	if decision, err := openLog(t, dir).Begin(base); err != nil || decision.State != OperationCompleted {
		t.Fatalf("the same call after reopening = %+v, %v, want completed", decision, err)
	}
}

func TestNewInvocationOfACompletedOperationRunsAgain(t *testing.T) {
	dir := t.TempDir()
	first := tools.Call{ID: "call_1", Invocation: "p1/1/0", Tool: tools.ToolRunCommand, Body: "go test"}
	log := openLog(t, dir)
	beginAndComplete(t, log, first)

	log = openLog(t, dir)
	if decision, err := log.Begin(first); err != nil || decision.State != OperationCompleted {
		t.Fatalf("second delivery = %+v, %v, want completed", decision, err)
	}
	again := first
	again.Invocation = "p2/1/0"
	beginAndComplete(t, log, again)
}

func TestUnresolvedOperationNeedsConfirmationToRepeat(t *testing.T) {
	dir := t.TempDir()
	lost := tools.Call{Invocation: "p1/1/0", Tool: tools.ToolRunCommand, Body: "send"}
	if _, err := openLog(t, dir).Begin(lost); err != nil {
		t.Fatal(err)
	}

	log := openLog(t, dir)
	repeat := lost
	repeat.Invocation = "p2/1/0"
	if !log.Unresolved(repeat) {
		t.Fatal("the interrupted operation was forgotten")
	}
	if decision, err := log.Begin(repeat); err != nil || decision.State != OperationStarted {
		t.Fatalf("unconfirmed repeat = %+v, %v, want started", decision, err)
	}
	other := tools.Call{Invocation: "p2/1/1", Tool: tools.ToolRunCommand, Body: "list"}
	if log.Unresolved(other) {
		t.Error("an unrelated command was held back")
	}
	repeat.RepeatConfirmed = true
	beginAndComplete(t, log, repeat)

	log = openLog(t, dir)
	repeat.Invocation, repeat.RepeatConfirmed = "p3/1/0", false
	if log.Unresolved(repeat) {
		t.Error("a repeat a person confirmed left the operation unresolved")
	}
	if decision, err := log.Begin(lost); err != nil || decision.State != OperationStarted {
		t.Fatalf("late delivery of the lost call = %+v, %v, want started", decision, err)
	}
}

// Version 1 records do not say which operation they stand for.
func TestLegacyRecords(t *testing.T) {
	dir := t.TempDir()
	writeJournal(t, dir,
		`{"version":1,"time":"2026-01-02T03:04:05Z","key":"k1","call_id":"call_1","tool":"write_file","phase":"started"}`+"\n"+
			`{"version":1,"time":"2026-01-02T03:04:05Z","key":"k1","call_id":"call_1","tool":"write_file","phase":"completed","succeeded":true}`+"\n"+
			`{"version":1,"time":"2026-01-02T03:04:05Z","key":"k2","call_id":"call_2","tool":"run_command","phase":"started"}`+"\n")
	log := openLog(t, dir)
	beginAndComplete(t, log, tools.Call{ID: "call_1", Tool: tools.ToolWriteFile, Path: "a", Body: "b"})
	command := tools.Call{ID: "call_9", Tool: tools.ToolRunCommand, Body: "anything"}
	if decision, err := log.Begin(command); err != nil || decision.State != OperationStarted {
		t.Fatalf("Begin = %+v, %v; the interrupted command could be this one", decision, err)
	}
	command.RepeatConfirmed = true
	beginAndComplete(t, log, command)
	if log := openLog(t, dir); log.Unresolved(tools.Call{Tool: tools.ToolRunCommand, Body: "anything"}) {
		t.Error("the legacy record is still unresolved after confirmation")
	}
}

func TestOperationLogRepairsAnInterruptedAppend(t *testing.T) {
	started := tools.Call{Invocation: "p1/1/0", Tool: tools.ToolRunCommand, Body: "first"}
	done := tools.Call{Invocation: "p1/1/1", Tool: tools.ToolRunCommand, Body: "second"}
	source := t.TempDir()
	log := openLog(t, source)
	if _, err := log.Begin(started); err != nil {
		t.Fatal(err)
	}
	beginAndComplete(t, log, done)
	data := readJournal(t, source)
	lines := strings.SplitAfter(strings.TrimSuffix(data, "\n"), "\n")
	last := lines[len(lines)-1]
	prefix := strings.TrimSuffix(data, last+"\n")

	for name, tc := range map[string]struct {
		journal string
		want    OperationState // of done, whose completion is the last record
	}{
		"only the newline missing": {prefix + last, OperationCompleted},
		"half a record":            {prefix + last[:len(last)/2], OperationStarted},
		"one byte":                 {prefix + "{", OperationStarted},
		"zero-filled":              {prefix + "\x00\x00\x00", OperationStarted},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeJournal(t, dir, tc.journal)
			log := openLog(t, dir)
			if decision, err := log.Begin(done); err != nil || decision.State != tc.want {
				t.Fatalf("interrupted operation = %+v, %v, want %v", decision, err, tc.want)
			}
			next := tools.Call{Invocation: "p2/1/0", Tool: tools.ToolRunCommand, Body: "third"}
			beginAndComplete(t, log, next)

			log = openLog(t, dir)
			if decision, err := log.Begin(next); err != nil || decision.State != OperationCompleted {
				t.Fatalf("operation after the repair = %+v, %v", decision, err)
			}
			if decision, err := log.Begin(started); err != nil || decision.State != OperationStarted {
				t.Fatalf("earlier intent = %+v, %v, want started", decision, err)
			}
		})
	}
}

// The other process died while this one had the journal open.
func TestOperationLogRepairsBeforeAppending(t *testing.T) {
	dir := t.TempDir()
	log := openLog(t, dir)
	beginAndComplete(t, log, tools.Call{Invocation: "a", Tool: tools.ToolRunCommand, Body: "first"})
	writeJournal(t, dir, readJournal(t, dir)+`{"version":2,"ti`)
	beginAndComplete(t, log, tools.Call{Invocation: "b", Tool: tools.ToolRunCommand, Body: "second"})
	openLog(t, dir)
}

func TestOperationLogRefusesDamageItCannotExplain(t *testing.T) {
	good := `{"version":2,"time":"2026-01-02T03:04:05Z","key":"k","tool":"run_command","phase":"started"}`
	for name, journal := range map[string]string{
		"interior fragment":     good + "\n" + good[:20] + "\n" + good + "\n",
		"interior and tail":     good[:20] + "\n" + good[:20],
		"unknown phase":         good + "\n" + strings.Replace(good, "started", "paused", 1) + "\n",
		"newer version at end":  good + "\n" + strings.Replace(good, `"version":2`, `"version":3`, 1),
		"complete invalid line": good + "\n" + "{}",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeJournal(t, dir, journal)
			if _, err := OpenOperationLog(dir, "session"); err == nil {
				t.Fatal("a damaged journal was accepted")
			}
			if got := readJournal(t, dir); !strings.HasPrefix(got, strings.TrimSuffix(journal, good[:20])) {
				t.Error("records were removed from a journal that was refused")
			}
		})
	}
}

func openLog(t *testing.T, dir string) *OperationLog {
	t.Helper()
	log, err := OpenOperationLog(dir, "session")
	if err != nil {
		t.Fatal(err)
	}
	return log
}

func beginAndComplete(t *testing.T, log *OperationLog, c tools.Call) {
	t.Helper()
	if decision, err := log.Begin(c); err != nil || decision.State != OperationNew {
		t.Fatalf("Begin = %+v, %v, want new", decision, err)
	}
	if err := log.Complete(c, true); err != nil {
		t.Fatal(err)
	}
}

func writeJournal(t *testing.T, dir, content string) {
	t.Helper()
	path := filepath.Join(dir, ".operations", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readJournal(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ".operations", "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestEditFileIsDurableSideEffect(t *testing.T) {
	if !IsDurableSideEffect(tools.Call{Tool: tools.ToolEditFile, Path: "a.go", OldText: "x", NewText: "y"}) {
		t.Fatal("edit_file must be journaled as a durable side effect")
	}
	if IsDurableSideEffect(tools.Call{Tool: tools.ToolEditFile, Path: "a.go", OldText: "x", NewText: "y", DryRun: true}) {
		t.Fatal("an edit_file dry run writes nothing and must not be journaled")
	}
}

func TestOperationKeyDistinguishesMultiEdits(t *testing.T) {
	multi := func(second string) tools.Call {
		c := tools.Call{Tool: tools.ToolEditFile, Path: "cfg.go", OldText: "A", NewText: "B", EditCount: 2}
		c.Edits[0] = tools.EditPair{OldText: "A", NewText: "B"}
		c.Edits[1] = tools.EditPair{OldText: "C", NewText: second}
		return c
	}
	first, replay := multi("D"), multi("D")
	if operationKey(first) == operationKey(multi("E")) {
		t.Fatal("multi-edits differing only in a later pair collided to one key")
	}
	if operationKey(first) != operationKey(replay) {
		t.Fatal("identical multi-edits produced different keys")
	}
}

// A fenced edit_file has no provider call ID, so its idempotency key must be
// derived from the replacement identity: two materially different edits to the
// same path must not collide (which would make the journal skip the second as
// a recovered duplicate), while an identical replay must.
func TestOperationKeyDistinguishesFencedEditReplacements(t *testing.T) {
	base := tools.Call{Tool: tools.ToolEditFile, Path: "cfg.go", OldText: "A", NewText: "B"}
	sameReplay := tools.Call{Tool: tools.ToolEditFile, Path: "cfg.go", OldText: "A", NewText: "B"}
	differentNew := tools.Call{Tool: tools.ToolEditFile, Path: "cfg.go", OldText: "A", NewText: "C"}
	differentOld := tools.Call{Tool: tools.ToolEditFile, Path: "cfg.go", OldText: "X", NewText: "B"}

	if operationKey(base) != operationKey(sameReplay) {
		t.Fatal("identical fenced edits produced different keys")
	}
	if operationKey(base) == operationKey(differentNew) || operationKey(base) == operationKey(differentOld) {
		t.Fatal("materially different fenced edits collided to one key")
	}
}

func TestOperationLogDoesNotPersistEditReplacementText(t *testing.T) {
	dir := t.TempDir()
	log, err := OpenOperationLog(dir, "session-edit-secret")
	if err != nil {
		t.Fatal(err)
	}
	call := tools.Call{Tool: tools.ToolEditFile, Path: "cfg.go", OldText: "OLD-SECRET-abc", NewText: "NEW-SECRET-xyz"}
	if _, err := log.Begin(call); err != nil {
		t.Fatal(err)
	}
	if err := log.Complete(call, true); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".operations", "session-edit-secret.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "SECRET") || strings.Contains(string(data), "cfg.go") {
		t.Fatalf("operation log leaked edit content: %s", data)
	}
}

// TestRejectedArgumentsAreNotJournaled: a call whose arguments failed to
// parse never reaches a producer. Journaling it recorded a "completed with an
// error" side effect for an operation that never happened.
func TestRejectedArgumentsAreNotJournaled(t *testing.T) {
	for _, c := range []tools.Call{
		{Tool: tools.ToolMoveFile, InputErr: "move_file needs one JSON object"},
		{Tool: tools.ToolWriteFile, Path: "a.go", InputErr: "bad body"},
		{Tool: tools.ToolRunCommand, InputErr: "bad body"},
		{Tool: "mcp__jira__create_issue", MCPServer: "jira", MCPTool: "create_issue", InputErr: "bad args"},
	} {
		if IsDurableSideEffect(c) {
			t.Errorf("%s with rejected arguments is journaled as a side effect", c.Tool)
		}
	}
	if !IsDurableSideEffect(tools.Call{Tool: tools.ToolMoveFile, Path: "a", Destination: "b"}) {
		t.Fatal("a valid move_file must still be journaled")
	}
}
