package history

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/patrikcze/llmtui/internal/atomicfile"
	"github.com/patrikcze/llmtui/internal/filelock"
	"github.com/patrikcze/llmtui/internal/tools"
)

// Journal record versions. Version 1 keyed a call by its provider ID alone, or
// by its content when it had none, so a v1 key can stand for a different
// operation than the one at hand. Version 1 records are still read, but only
// to know that something was left unresolved; they never answer for a new
// call. Builds that only know version 1 refuse a journal containing version 2.
const (
	operationLogVersion       = 2
	legacyOperationLogVersion = 1
)

const (
	phaseStarted   = "started"
	phaseCompleted = "completed"
	// phaseAcknowledged closes a started record whose outcome is unknown,
	// after a person saw that and decided to run the operation anyway.
	phaseAcknowledged = "acknowledged"
)

// OperationState describes what a durable journal already knows about one
// call.
type OperationState int

const (
	// OperationNew means the call may run now.
	OperationNew OperationState = iota
	// OperationStarted means this same operation was begun earlier and no
	// outcome was recorded, so its effect may or may not have happened.
	OperationStarted
	// OperationCompleted means this exact call was delivered a second time.
	OperationCompleted
)

// OperationDecision is returned before a side effect. Neither Started nor
// Completed is safe to execute.
type OperationDecision struct {
	State     OperationState
	Succeeded bool
}

type operationRecord struct {
	Version   int       `json:"version"`
	Time      time.Time `json:"time"`
	Key       string    `json:"key"`
	Digest    string    `json:"digest,omitempty"`
	CallID    string    `json:"call_id,omitempty"`
	Tool      string    `json:"tool"`
	Phase     string    `json:"phase"`
	Succeeded bool      `json:"succeeded,omitempty"`
}

// OperationLog is an append-only, fsynced per-session write-ahead log. It
// stores hashes and tool names, never command bodies, paths, arguments, or
// outputs.
//
// Three identities are kept apart. A provider's call ID only correlates a
// result with its request; providers omit and reuse them. A call's Invocation
// is assigned when a model reply is accepted, and is what the journal key is
// built from, together with a digest of everything that shapes the effect: the
// same accepted call delivered twice runs once, while asking for the same
// thing again is a new operation and runs again. The digest alone answers one
// more question, whether an earlier identical operation was interrupted before
// its outcome was known; such a call needs a person's decision.
type OperationLog struct {
	mu     sync.Mutex
	path   string
	states map[string]operationRecord
}

// OpenOperationLog opens (or recovers) the journal for one session.
func OpenOperationLog(dir, session string) (*OperationLog, error) {
	if err := validName(session); err != nil {
		return nil, err
	}
	operationsDir := filepath.Join(dir, ".operations")
	if err := os.MkdirAll(operationsDir, 0o700); err != nil {
		return nil, fmt.Errorf("create operation log directory: %w", err)
	}
	path := filepath.Join(operationsDir, session+".jsonl")
	log := &OperationLog{path: path, states: make(map[string]operationRecord)}
	if err := log.recover(); err != nil {
		return nil, err
	}
	return log, nil
}

// copyOperationLog gives a renamed session the journal it has kept so far.
// Records are told apart by their operation, so those of another session with
// the old name do no harm.
func copyOperationLog(dir, from, to string) error {
	if from == to {
		return nil
	}
	source := filepath.Join(dir, ".operations", from+".jsonl")
	if _, err := os.Stat(source); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	release, err := filelock.Acquire(source, filelock.DefaultTimeout)
	if err != nil {
		return fmt.Errorf("copy operation log: %w", err)
	}
	defer release()
	data, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("copy operation log: %w", err)
	}
	if err := atomicfile.WriteFile(filepath.Join(dir, ".operations", to+".jsonl"), data, 0o600); err != nil {
		return fmt.Errorf("copy operation log: %w", err)
	}
	return nil
}

// IsDurableSideEffect reports calls that must be journaled before execution.
// MCP tools are treated as mutating because their schemas do not communicate
// effect semantics. A call whose arguments were rejected before execution
// (InputErr) is never dispatched, so it has no effect to journal; recording
// it would only add an operation that never happened.
func IsDurableSideEffect(c tools.Call) bool {
	if c.InputErr != "" {
		return false
	}
	return c.MCPServer != "" || c.Tool == tools.ToolWriteFile ||
		(c.Tool == tools.ToolEditFile && !c.DryRun) || c.Tool == tools.ToolRunCommand ||
		c.Tool == tools.ToolCreateDirectory || c.Tool == tools.ToolMoveFile
}

// Unresolved reports whether an operation with the same effect as c was begun
// earlier, in this or a previous process, and never recorded an outcome. A
// version 1 record does not say which operation it was, so any unresolved one
// for the same tool counts.
func (l *OperationLog) Unresolved(c tools.Call) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.unresolved(c)) > 0
}

func (l *OperationLog) unresolved(c tools.Call) []string {
	digest, tool := operationDigest(c), operationTool(c)
	var keys []string
	for key, record := range l.states {
		if record.Phase != phaseStarted || record.Tool != tool {
			continue
		}
		if record.Version == legacyOperationLogVersion || record.Digest == digest {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

// Begin durably records intent before a side effect. A call that was already
// begun or completed is returned as such without appending, and must not be
// executed. So is a new call whose effect an interrupted operation may already
// have had, unless c.RepeatConfirmed says a person chose to run it.
func (l *OperationLog) Begin(c tools.Call) (OperationDecision, error) {
	if l == nil {
		return OperationDecision{}, errors.New("operation log is unavailable")
	}
	key := operationKey(c)
	l.mu.Lock()
	defer l.mu.Unlock()
	if record, ok := l.states[key]; ok {
		switch record.Phase {
		case phaseCompleted:
			return OperationDecision{State: OperationCompleted, Succeeded: record.Succeeded}, nil
		case phaseAcknowledged:
			return OperationDecision{State: OperationStarted}, nil
		}
	}
	unresolved := l.unresolved(c)
	if len(unresolved) > 0 && !c.RepeatConfirmed {
		return OperationDecision{State: OperationStarted}, nil
	}
	now := time.Now().UTC()
	var records []operationRecord
	for _, old := range unresolved {
		if old == key {
			continue // the new record below takes its place
		}
		record := l.states[old]
		record.Time, record.Phase = now, phaseAcknowledged
		records = append(records, record)
	}
	records = append(records, operationRecord{
		Version: operationLogVersion,
		Time:    now,
		Key:     key,
		Digest:  operationDigest(c),
		CallID:  c.ID,
		Tool:    operationTool(c),
		Phase:   phaseStarted,
	})
	if err := l.append(records...); err != nil {
		return OperationDecision{}, err
	}
	for _, record := range records {
		l.states[record.Key] = record
	}
	return OperationDecision{State: OperationNew}, nil
}

// Complete durably records the observed outcome after execution.
func (l *OperationLog) Complete(c tools.Call, succeeded bool) error {
	if l == nil {
		return errors.New("operation log is unavailable")
	}
	key := operationKey(c)
	l.mu.Lock()
	defer l.mu.Unlock()
	record, ok := l.states[key]
	if !ok || record.Phase != phaseStarted {
		return fmt.Errorf("operation %s was not started", key)
	}
	record.Time = time.Now().UTC()
	record.Phase = phaseCompleted
	record.Succeeded = succeeded
	if err := l.append(record); err != nil {
		return err
	}
	l.states[key] = record
	return nil
}

func (l *OperationLog) recover() error {
	if _, err := os.Stat(l.path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	release, err := filelock.Acquire(l.path, filelock.DefaultTimeout)
	if err != nil {
		return fmt.Errorf("open operation log: %w", err)
	}
	defer release()
	file, err := os.OpenFile(l.path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open operation log: %w", err)
	}
	defer file.Close()
	if err := repairTail(file); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("read operation log: %w", err)
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), maxOperationRecordBytes)
	line := 0
	for scanner.Scan() {
		line++
		record, err := parseOperationRecord(scanner.Bytes())
		if err != nil {
			return fmt.Errorf("operation log line %d: %w", line, err)
		}
		l.states[record.Key] = record
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read operation log: %w", err)
	}
	return nil
}

const maxOperationRecordBytes = 1024 * 1024

func parseOperationRecord(line []byte) (operationRecord, error) {
	var record operationRecord
	if err := json.Unmarshal(line, &record); err != nil {
		return record, fmt.Errorf("parse record: %w", err)
	}
	if (record.Version != operationLogVersion && record.Version != legacyOperationLogVersion) || record.Key == "" ||
		(record.Phase != phaseStarted && record.Phase != phaseCompleted && record.Phase != phaseAcknowledged) {
		return record, errors.New("invalid record")
	}
	return record, nil
}

// repairTail makes the journal end at a record boundary. A crash or a full
// disk can cut the last append short. If only its newline is missing the
// record is kept and the newline added. Otherwise the fragment is dropped,
// which loses nothing: an intent is acted on only after its record is synced,
// and an operation whose completion was cut stays started, hence unresolved.
// Damage anywhere else is not repaired and keeps the journal closed.
//
// The caller holds the journal's lock.
func repairTail(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect operation log: %w", err)
	}
	size := info.Size()
	if size == 0 {
		return nil
	}
	window := min(size, maxOperationRecordBytes)
	tail := make([]byte, window)
	if _, err := file.ReadAt(tail, size-window); err != nil {
		return fmt.Errorf("read operation log: %w", err)
	}
	if tail[len(tail)-1] == '\n' {
		return nil
	}
	start := bytes.LastIndexByte(tail, '\n') + 1
	if start == 0 && window < size {
		return errors.New("operation log ends in an oversized record")
	}
	if json.Valid(tail[start:]) {
		if _, err := file.WriteAt([]byte{'\n'}, size); err != nil {
			return fmt.Errorf("repair operation log: %w", err)
		}
	} else if err := file.Truncate(size - window + int64(start)); err != nil {
		return fmt.Errorf("repair operation log: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync operation log: %w", err)
	}
	return nil
}

func (l *OperationLog) append(records ...operationRecord) (err error) {
	var data []byte
	for _, record := range records {
		line, err := json.Marshal(record)
		if err != nil {
			return fmt.Errorf("encode operation record: %w", err)
		}
		data = append(append(data, line...), '\n')
	}
	release, err := filelock.Acquire(l.path, filelock.DefaultTimeout)
	if err != nil {
		return fmt.Errorf("open operation log: %w", err)
	}
	defer release()
	file, err := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open operation log: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close operation log: %w", closeErr)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		return fmt.Errorf("secure operation log: %w", err)
	}
	// Another process may have died while appending since this one opened the
	// journal; writing after its fragment would corrupt the interior.
	if err := repairTail(file); err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect operation log: %w", err)
	}
	if _, err := file.WriteAt(data, info.Size()); err != nil {
		_ = file.Truncate(info.Size())
		return fmt.Errorf("append operation log: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync operation log: %w", err)
	}
	return nil
}

// operationKey identifies one delivered call. A call without an Invocation
// did not come through the TUI's acceptance point; its provider ID, or failing
// that its content, has to stand in.
func operationKey(c tools.Call) string {
	kind, identity := "invocation", c.Invocation
	if identity == "" {
		kind, identity = "call-id", strings.TrimSpace(c.ID)
	}
	if identity == "" {
		kind = "content"
	}
	return hashFields("operation-key", kind, identity, operationDigest(c))
}

// operationDigest identifies an effect: the tool, its target, and every
// argument or precondition that changes what running it does.
func operationDigest(c tools.Call) string {
	fields := []string{
		"operation-digest", operationTool(c), c.Path, c.Destination, c.Body, c.MCPArgs,
		c.OldText, c.NewText, c.ExpectedResourceID, strconv.FormatBool(c.DryRun), strconv.Itoa(c.EditCount),
	}
	for _, pair := range tools.EditPairs(c) {
		fields = append(fields, pair.OldText, pair.NewText)
	}
	return hashFields(fields...)
}

// hashFields hashes a list of strings with each length written first, so no
// two different lists can produce the same input.
func hashFields(fields ...string) string {
	hash := sha256.New()
	var length [8]byte
	for _, field := range fields {
		binary.BigEndian.PutUint64(length[:], uint64(len(field)))
		hash.Write(length[:])
		hash.Write([]byte(field))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func operationTool(c tools.Call) string {
	if c.MCPServer != "" {
		return "mcp:" + c.MCPServer + "/" + c.MCPTool
	}
	return c.Tool
}
