package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/patrikcze/llmtui/internal/entity"
)

type searchMatcher struct{ re *regexp.Regexp }

func newSearchMatcher(call Call) (searchMatcher, error) {
	pattern := call.Body
	if call.SearchLiteral {
		pattern = regexp.QuoteMeta(pattern)
	}
	if !searchCaseSensitive(call.SearchCaseSensitive) {
		pattern = "(?i:" + pattern + ")"
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return searchMatcher{}, withCode(fmt.Errorf("grep pattern: %w", err), "invalid_pattern", RetryCorrectInput)
	}
	return searchMatcher{re: re}, nil
}

type searchScanStats struct {
	filesEligible int64
	filesScanned  int64
	sourceBytes   int64
	skipped       map[string]int64
	complete      bool
	textComplete  bool
}

func newSearchScanStats() searchScanStats {
	return searchScanStats{skipped: make(map[string]int64), complete: true, textComplete: true}
}

func (r *Runner) grepFilesPage(ctx context.Context, call Call) (string, ResultMeta, []Capture, error) {
	meta := ResultMeta{Effect: EffectNone}
	if err := ValidateSearchCall(&call); err != nil {
		return "", meta, nil, withCode(err, "invalid_arguments", RetryCorrectInput)
	}
	limit, _ := defaultSearchLimit(call.SearchLimit)
	if call.SearchCursor != "" {
		cursor, err := r.takeSearchCursor(call.SearchCursor, "", limit, ToolGrep)
		if err != nil {
			return "", meta, nil, err
		}
		start := cursor.Offset
		end := min(start+limit, len(cursor.Rows))
		rows := cursor.Rows[start:end]
		meta.Outcome = OutcomeOK
		meta.Search = SearchCoverage{MatchesReturned: int64(len(rows)), MatchesCaptured: int64(len(cursor.Rows)), TextComplete: rowsTextComplete(rows)}
		meta.Coverage = Coverage{SourceComplete: true, CaptureComplete: true, PreviewComplete: true, RetainedBytes: int64(len(searchRowsOutput(rows)))}
		if end < len(cursor.Rows) {
			meta.Window = &Window{NextCursor: call.SearchCursor}
		}
		return searchRowsOutput(rows), meta, nil, nil
	}

	var rows []searchRow
	stats := newSearchScanStats()
	var err error
	if strings.TrimSpace(call.ResourceID) != "" {
		rows, stats, err = r.scanSearchResource(ctx, call, limit)
	} else {
		rows, stats, err = r.scanSearchWorkspace(ctx, call)
	}
	if err != nil {
		return "", meta, nil, err
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Path != rows[j].Path {
			return rows[i].Path < rows[j].Path
		}
		return rows[i].Line < rows[j].Line
	})
	if len(rows) > maxSearchRows {
		rows = rows[:maxSearchRows]
		stats.complete = false
		stats.skipped["matches"]++
	}
	body, bodyErr := canonicalSearchJSONL(rows)
	capturedRows := rows
	if bodyErr != nil {
		return "", meta, nil, fmt.Errorf("encode search result set: %w", bodyErr)
	}
	if n := bytes.Count(body, []byte{'\n'}); n < len(capturedRows) {
		capturedRows = capturedRows[:n]
		stats.complete = false
		stats.skipped["retention"]++
	}
	pageEnd := min(limit, len(capturedRows))
	page := capturedRows[:pageEnd]
	meta.Search = SearchCoverage{MatchesReturned: int64(len(page)), MatchesCaptured: int64(len(capturedRows)), TextComplete: rowsTextComplete(page), FilesEligible: stats.filesEligible, FilesScanned: stats.filesScanned, SourceBytes: stats.sourceBytes, Skipped: stats.skipped}
	if stats.complete {
		total := int64(len(capturedRows))
		meta.Search.MatchesTotal = &total
	}
	meta.Coverage = Coverage{SourceComplete: stats.complete, CaptureComplete: len(capturedRows) == len(rows), PreviewComplete: true, ObservedBytes: stats.sourceBytes, RetainedBytes: int64(len(searchRowsOutput(page))), Reasons: searchReasons(stats)}
	meta.Outcome = OutcomeOK
	if !stats.complete {
		meta.Outcome = OutcomePartial
	}
	if len(page) == 0 {
		output := fmt.Sprintf("no matches for %q", call.Body)
		if !stats.complete {
			output += " (partial search; incomplete source coverage" + reasonSuffix(searchReasons(stats)) + ")"
		}
		return output, meta, searchCaptures(call, capturedRows, body), nil
	}
	var token string
	if stats.complete && len(capturedRows) > pageEnd && r.searchCaptureEnabled {
		queryHash := searchQueryHash(call)
		token, err = r.putSearchCursor(searchCursor{Kind: ToolGrep, QueryHash: queryHash, Rows: capturedRows, Offset: pageEnd})
		if err != nil {
			meta.Coverage.Reasons = append(meta.Coverage.Reasons, "retention_unavailable")
		} else if token != "" {
			meta.Window = &Window{NextCursor: token}
		}
	}
	output := searchRowsOutput(page)
	if len(capturedRows) > pageEnd && token == "" {
		meta.Coverage.Reasons = append(meta.Coverage.Reasons, "retention_unavailable")
		output += "\n\n[pagination unavailable: retention_unavailable]"
	}
	if !stats.complete {
		output += fmt.Sprintf("\n\n[partial search: source coverage incomplete%s; captured=%d; returned=%d]", reasonSuffix(searchReasons(stats)), len(capturedRows), len(page))
	}
	if token != "" {
		output += fmt.Sprintf("\n\n[search cursor: %s; captured=%d; returned=%d]", token, len(capturedRows), len(page))
	}
	return output, meta, searchCaptures(call, capturedRows, body), nil
}

func searchCaptures(call Call, rows []searchRow, body []byte) []Capture {
	if len(body) == 0 || len(rows) == 0 {
		return nil
	}
	resource := entity.ResourceMetadata{ContentType: "application/x-ndjson", BodyDigest: digestBytes(body), Observation: entity.ObservationMetadata{Acquisition: "local", Freshness: "snapshot"}}
	if call.ResourceID != "" {
		if id, err := entity.ParseID(call.ResourceID); err == nil {
			resource.ParentID, resource.Relation = id, "search_of"
		}
	}
	return []Capture{{Kind: entity.KindSearchResult, Label: "grep result set", Trust: entity.TrustWorkspaceUntrusted, ContentType: "application/x-ndjson", Body: body, BodyDigest: digestBytes(body), Resource: resource}}
}

func rowsTextComplete(rows []searchRow) bool {
	for _, row := range rows {
		if !row.TextComplete {
			return false
		}
	}
	return true
}

// reasonSuffix spells out why coverage is incomplete.
func reasonSuffix(reasons []string) string {
	if len(reasons) == 0 {
		return ""
	}
	return ": " + strings.Join(reasons, ", ")
}

func searchReasons(stats searchScanStats) []string {
	if len(stats.skipped) == 0 {
		return nil
	}
	out := make([]string, 0, len(stats.skipped))
	for key := range stats.skipped {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func (r *Runner) scanSearchWorkspace(ctx context.Context, call Call) ([]searchRow, searchScanStats, error) {
	stats := newSearchScanStats()
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return nil, stats, fmt.Errorf("open workspace root: %w", err)
	}
	defer func() { _ = root.Close() }()
	base, err := r.resolve(call.Path)
	if err != nil {
		return nil, stats, withCode(err, "safety_block", RetryCorrectInput)
	}
	baseRel, err := filepath.Rel(r.root, base)
	if err != nil {
		return nil, stats, withCode(err, "safety_block", RetryCorrectInput)
	}
	baseRel = filepath.ToSlash(baseRel)
	if baseRel == "." {
		baseRel = "."
	}
	info, err := root.Stat(baseRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, stats, missingPathError(root, baseRel, ToolGrep)
		}
		return nil, stats, withCode(fmt.Errorf("grep: %w", err), "not_found", RetryCorrectInput)
	}
	matcher, err := newSearchMatcher(call)
	if err != nil {
		return nil, stats, err
	}
	paths := make([]string, 0, 128)
	explicitPath := filepath.ToSlash(filepath.Clean(strings.TrimSpace(call.Path)))
	if !info.IsDir() {
		paths = append(paths, baseRel)
		if !IsSecretPath(baseRel) || baseRel == explicitPath {
			stats.filesEligible = 1
		}
	} else {
		paths, err = collectSearchPaths(ctx, root.FS(), baseRel, explicitPath, call.Filter, &stats)
		if err != nil {
			if ctx.Err() != nil {
				return nil, stats, fmt.Errorf("grep: %w", ctx.Err())
			}
			return nil, stats, fmt.Errorf("grep: %w", err)
		}
	}
	sort.Strings(paths)
	var rows []searchRow
	remaining := int64(maxSearchSourceBytes)
	for _, rel := range paths {
		if err := ctx.Err(); err != nil {
			return nil, stats, fmt.Errorf("grep: %w", err)
		}
		if remaining <= 0 {
			stats.complete = false
			stats.skipped["bytes"]++
			break
		}
		fileRows, used, complete, textComplete, reason, err := scanSearchFile(ctx, root, rel, matcher, call.SearchContext, remaining, int64(r.maxKB)*1024)
		if err != nil {
			return nil, stats, err
		}
		stats.filesScanned++
		stats.sourceBytes += used
		remaining -= used
		rows = append(rows, fileRows...)
		if !complete {
			stats.complete = false
		}
		if !textComplete {
			stats.textComplete = false
		}
		if reason != "" {
			stats.skipped[reason]++
		}
	}
	return rows, stats, nil
}

// collectSearchPaths lists the files under baseRel to search. A directory that
// cannot be read leaves the rest searchable but the scan incomplete.
func collectSearchPaths(ctx context.Context, fsys fs.FS, baseRel, explicitPath, filter string, stats *searchScanStats) ([]string, error) {
	paths := make([]string, 0, 128)
	err := fs.WalkDir(fsys, baseRel, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			stats.complete = false
			stats.skipped["unreadable"]++
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			if name != baseRel && isGitMetadataPath(name) {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 || isGitMetadataPath(name) {
			return nil
		}
		if filter != "" {
			relToBase := name
			if baseRel != "." {
				relToBase = strings.TrimPrefix(name, baseRel+"/")
			}
			matched, err := matchSearchGlob(filter, relToBase)
			if err != nil {
				return err
			}
			if !matched {
				return nil
			}
		}
		if !IsSecretPath(name) || name == explicitPath {
			paths = append(paths, name)
			stats.filesEligible++
		}
		if len(paths) >= maxSearchFiles {
			stats.complete = false
			stats.skipped["files"]++
			return fs.SkipAll
		}
		return nil
	})
	return paths, err
}

func scanSearchFile(ctx context.Context, root *os.Root, rel string, matcher searchMatcher, contextLines int, budget, configuredFileLimit int64) ([]searchRow, int64, bool, bool, string, error) {
	file, err := root.Open(rel)
	if err != nil {
		return nil, 0, false, true, "unreadable", nil
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, 0, false, true, "unreadable", nil
	}
	fileLimit := int64(maxSearchFileBytes)
	if configuredFileLimit > 0 && configuredFileLimit < fileLimit {
		fileLimit = configuredFileLimit
	}
	if info.Size() > fileLimit {
		return nil, 0, false, true, "large", nil
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, false, true, "cancelled", fmt.Errorf("grep: %w", err)
	}
	limit := min(budget, fileLimit)
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, int64(len(data)), false, true, "unreadable", nil
	}
	complete, reason := true, ""
	if int64(len(data)) > limit {
		// Search only the lines that are there as a whole.
		complete, reason = false, "bytes"
		data = data[:bytes.LastIndexByte(data[:limit], '\n')+1]
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, int64(len(data)), true, true, "binary", nil
	}
	rows := scanSearchBytes(string(data), "", matcher, contextLines)
	for i := range rows {
		rows[i].Path = rel
	}
	return rows, int64(len(data)), complete, rowsTextComplete(rows), reason, nil
}

func (r *Runner) scanSearchResource(ctx context.Context, call Call, _ int) ([]searchRow, searchScanStats, error) {
	stats := newSearchScanStats()
	if r.Resources == nil {
		return nil, stats, withCode(fmt.Errorf("resource retention is not enabled"), "resource_unavailable", RetryReread)
	}
	id, err := entity.ParseID(call.ResourceID)
	if err != nil {
		return nil, stats, withCode(fmt.Errorf("invalid resource_id %q: %w", call.ResourceID, err), "invalid_arguments", RetryCorrectInput)
	}
	view, lease, err := r.Resources.OpenBody(ctx, id)
	if err != nil {
		code := "resource_unavailable"
		if errors.Is(err, entity.ErrNotAResourceBody) {
			code = "wrong_resource_kind"
		}
		if strings.Contains(strings.ToLower(err.Error()), "lifetime has ended") {
			code = "resource_expired"
		}
		return nil, stats, withCode(err, code, RetryReread)
	}
	defer func() { _ = lease.Close() }()
	matcher, err := newSearchMatcher(call)
	if err != nil {
		return nil, stats, err
	}
	if lease.Size() > maxSearchSourceBytes {
		stats.complete = false
		stats.skipped["bytes"]++
	}
	readSize := min(lease.Size(), maxSearchSourceBytes)
	data := make([]byte, readSize)
	if readSize > 0 {
		if _, err := lease.ReadAt(data, 0); err != nil && err != io.EOF {
			return nil, stats, fmt.Errorf("read retained search body: %w", err)
		}
	}
	stats.filesEligible, stats.filesScanned, stats.sourceBytes = 1, 1, int64(len(data))
	rows := scanSearchBytes(string(data), call.ResourceID, matcher, call.SearchContext)
	for i := range rows {
		rows[i].ResourceID = call.ResourceID
		rows[i].Path = ""
	}
	stats.textComplete = rowsTextComplete(rows)
	if view.Resource.FileVersion != nil && !view.Resource.FileVersion.Complete {
		stats.complete = false
	}
	return rows, stats, nil
}

// scanSearchBytes matches every line of data in full. Only the text it hands
// back is shortened, see shownLine.
func scanSearchBytes(data, resourceID string, matcher searchMatcher, contextLines int) []searchRow {
	lines := strings.SplitAfter(data, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	shown := func(i, matchStart, matchEnd int) (string, bool) {
		return shownLine(strings.TrimSuffix(strings.TrimSuffix(lines[i], "\n"), "\r"), matchStart, matchEnd)
	}
	rows := make([]searchRow, 0)
	var offset int64
	for i, raw := range lines {
		start := offset
		offset += int64(len(raw))
		match := matcher.re.FindStringIndex(strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r"))
		if match == nil {
			continue
		}
		row := searchRow{ResourceID: resourceID, Line: int64(i + 1), StartByte: start, EndByte: offset}
		row.Text, row.TextComplete = shown(i, match[0], match[1])
		for j := max(0, i-contextLines); j < i; j++ {
			text, _ := shown(j, 0, 0)
			row.Before = append(row.Before, text)
		}
		for j := i + 1; j <= min(len(lines)-1, i+contextLines); j++ {
			text, _ := shown(j, 0, 0)
			row.After = append(row.After, text)
		}
		rows = append(rows, row)
	}
	return rows
}

// shownLine bounds the text shown for a line and reports whether it is the
// line as it is. A long line is cut around the match, with its size.
func shownLine(line string, matchStart, matchEnd int) (string, bool) {
	if len(line) <= maxSearchLineBytes {
		text := strings.ToValidUTF8(line, "�")
		return text, text == line
	}
	const lead = 256 // kept before a match far into the line
	start := 0
	if matchEnd > maxSearchLineBytes {
		start = max(0, matchStart-lead)
	}
	end := min(len(line), start+maxSearchLineBytes)
	for start > 0 && start < len(line) && !utf8.RuneStart(line[start]) {
		start++
	}
	for end < len(line) && end > start && !utf8.RuneStart(line[end]) {
		end--
	}
	return fmt.Sprintf("%s [shortened: bytes %d-%d of %d in this line]", strings.ToValidUTF8(line[start:end], "�"), start, end, len(line)), false
}

func (r *Runner) globFilesPage(ctx context.Context, call Call) (string, ResultMeta, []Capture, error) {
	meta := ResultMeta{Effect: EffectNone}
	limit, err := listingLimit(call.SearchLimit)
	if err != nil {
		return "", meta, nil, withCode(err, "invalid_arguments", RetryCorrectInput)
	}
	if call.SearchCursor != "" {
		cursor, err := r.takeSearchCursor(call.SearchCursor, "", limit, ToolGlob)
		if err != nil {
			return "", meta, nil, err
		}
		start, end := cursor.Offset, min(cursor.Offset+limit, len(cursor.Entries))
		meta.Outcome = OutcomeOK
		meta.Coverage = Coverage{SourceComplete: true, CaptureComplete: true, PreviewComplete: true, TotalLines: int64Ptr(int64(len(cursor.Entries)))}
		if end < len(cursor.Entries) {
			meta.Window = &Window{NextCursor: call.SearchCursor}
		}
		displayToken := ""
		if end < len(cursor.Entries) {
			displayToken = call.SearchCursor
		}
		return formatListingPage(cursor.Entries[start:end], start, end, len(cursor.Entries), displayToken, &meta), meta, nil, nil
	}
	pattern, err := normalizeGlobPattern(call.Body)
	if err != nil {
		return "", meta, nil, withCode(err, "invalid_pattern", RetryCorrectInput)
	}
	entries, incomplete, err := r.collectGlob(ctx, call.Path, newGlobMatcher(pattern, call.Filter, call.SearchCaseSensitive))
	if err != nil {
		return "", meta, nil, err
	}
	complete := len(incomplete) == 0
	pageEnd := min(limit, len(entries))
	meta.Outcome = OutcomeOK
	meta.Coverage = Coverage{SourceComplete: complete, CaptureComplete: complete, PreviewComplete: true, TotalLines: int64Ptr(int64(len(entries))), Reasons: incomplete}
	if !complete {
		meta.Outcome = OutcomePartial
	}
	var token string
	if complete && pageEnd < len(entries) && r.searchCaptureEnabled {
		token, err = r.putSearchCursor(searchCursor{Kind: ToolGlob, QueryHash: listingHash(call), Entries: entries, Offset: pageEnd})
		if err != nil {
			meta.Coverage.Reasons = append(meta.Coverage.Reasons, "retention_unavailable")
		}
	}
	out := formatListingPage(entries[:pageEnd], 0, pageEnd, len(entries), token, &meta)
	if !complete {
		out += "\n\n[partial listing: some entries are missing" + reasonSuffix(incomplete) + "]"
	}
	if len(entries) > pageEnd && token == "" {
		meta.Coverage.Reasons = append(meta.Coverage.Reasons, "retention_unavailable")
		out += "\n\n[pagination unavailable: retention_unavailable]"
	}
	if token != "" {
		meta.Window = &Window{NextCursor: token}
	}
	return out, meta, listingCapture(entries, token), nil
}

func (r *Runner) listDirPage(ctx context.Context, rel string, requestedLimit int, token string) (string, ResultMeta, []Capture, error) {
	meta := ResultMeta{Effect: EffectNone}
	limit, err := listingLimit(requestedLimit)
	if err != nil {
		return "", meta, nil, withCode(err, "invalid_arguments", RetryCorrectInput)
	}
	if strings.TrimSpace(token) != "" {
		cursor, err := r.takeSearchCursor(token, "", limit, ToolListDir)
		if err != nil {
			return "", meta, nil, err
		}
		start, end := cursor.Offset, min(cursor.Offset+limit, len(cursor.Entries))
		meta.Outcome = OutcomeOK
		meta.Coverage = Coverage{SourceComplete: true, CaptureComplete: true, PreviewComplete: true, TotalLines: int64Ptr(int64(len(cursor.Entries)))}
		displayToken := ""
		if end < len(cursor.Entries) {
			displayToken = token
		}
		out := formatListingPage(cursor.Entries[start:end], start, end, len(cursor.Entries), displayToken, &meta)
		if end >= len(cursor.Entries) {
			meta.Window = nil
		} else {
			meta.Window = &Window{NextCursor: token}
		}
		return out, meta, nil, nil
	}

	root, err := os.OpenRoot(r.root)
	if err != nil {
		return "", meta, nil, fmt.Errorf("open workspace root: %w", err)
	}
	defer func() { _ = root.Close() }()
	base, err := r.resolve(rel)
	if err != nil {
		return "", meta, nil, withCode(err, "safety_block", RetryCorrectInput)
	}
	baseRel, err := filepath.Rel(r.root, base)
	if err != nil {
		return "", meta, nil, withCode(err, "safety_block", RetryCorrectInput)
	}
	baseRel = filepath.ToSlash(baseRel)
	if baseRel == "." {
		baseRel = "."
	}
	dir, err := root.Open(baseRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", meta, nil, missingPathError(root, baseRel, ToolListDir)
		}
		return "", meta, nil, withCode(fmt.Errorf("list directory: %w", err), "not_found", RetryCorrectInput)
	}
	defer dir.Close()
	reader := dir
	entries := make([]string, 0, 128)
	complete := true
	for {
		if err := ctx.Err(); err != nil {
			return "", meta, nil, fmt.Errorf("list directory: %w", err)
		}
		batch, readErr := reader.ReadDir(256)
		for _, entry := range batch {
			if len(entries) >= maxSearchRows {
				complete = false
				break
			}
			name := entry.Name()
			if entry.IsDir() {
				name += "/"
			}
			entries = append(entries, name)
		}
		if !complete || readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", meta, nil, withCode(fmt.Errorf("list directory: %w", readErr), "not_found", RetryCorrectInput)
		}
	}
	sort.Strings(entries)
	meta.Outcome = OutcomeOK
	meta.Coverage = Coverage{SourceComplete: complete, CaptureComplete: complete, PreviewComplete: true, TotalLines: int64Ptr(int64(len(entries)))}
	if !complete {
		meta.Outcome = OutcomePartial
		meta.Coverage.Reasons = []string{"entries"}
	}
	pageEnd := min(limit, len(entries))
	var next string
	if complete && pageEnd < len(entries) && r.searchCaptureEnabled {
		next, err = r.putSearchCursor(searchCursor{Kind: ToolListDir, Entries: entries, Offset: pageEnd})
		if err != nil {
			meta.Coverage.Reasons = append(meta.Coverage.Reasons, "retention_unavailable")
		}
	}
	out := formatListingPage(entries[:pageEnd], 0, pageEnd, len(entries), next, &meta)
	if len(entries) > pageEnd && next == "" {
		meta.Coverage.Reasons = append(meta.Coverage.Reasons, "retention_unavailable")
		out += "\n\n[pagination unavailable: retention_unavailable]"
	}
	if next != "" {
		meta.Window = &Window{NextCursor: next}
	}
	return out, meta, listingCapture(entries, next), nil
}

func listingLimit(limit int) (int, error) {
	if limit == 0 {
		return maxSearchPageLimit, nil
	}
	return defaultSearchLimit(limit)
}

func listingHash(call Call) string {
	return searchQueryHash(Call{Tool: call.Tool, Body: call.Body, Path: call.Path, Filter: call.Filter, SearchCaseSensitive: call.SearchCaseSensitive})
}

func formatListingPage(entries []string, start, end, total int, token string, meta *ResultMeta) string {
	if len(entries) == 0 {
		if total == 0 {
			return "(empty directory)"
		}
		return "no entries"
	}
	out := strings.Join(entries, "\n")
	if token != "" {
		out += fmt.Sprintf("\n\n[%s entries %d-%d of %d; cursor: %s]", "listing", start+1, end, total, token)
	}
	meta.Coverage.ObservedBytes, meta.Coverage.RetainedBytes = int64(len(out)), int64(len(out))
	return out
}

func listingCapture(entries []string, token string) []Capture {
	if len(entries) == 0 || token == "" {
		return nil
	}
	body, _ := json.Marshal(entries)
	return []Capture{{Kind: entity.KindSearchResult, Label: "listing result set", Trust: entity.TrustWorkspaceUntrusted, ContentType: "application/json", Body: body, BodyDigest: digestBytes(body)}}
}

// collectGlob returns the matching files and why some may be missing.
func (r *Runner) collectGlob(ctx context.Context, rel string, matcher globMatcher) ([]string, []string, error) {
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace root: %w", err)
	}
	defer func() { _ = root.Close() }()
	base, err := r.resolve(rel)
	if err != nil {
		return nil, nil, withCode(err, "safety_block", RetryCorrectInput)
	}
	baseRel, _ := filepath.Rel(r.root, base)
	baseRel = filepath.ToSlash(baseRel)
	if baseRel == "." {
		baseRel = "."
	}
	if _, err := root.Stat(baseRel); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, missingPathError(root, baseRel, ToolGlob)
		}
		return nil, nil, withCode(fmt.Errorf("glob: %w", err), "not_found", RetryCorrectInput)
	}
	entries := make([]string, 0, 128)
	var unreadable, capped bool
	err = fs.WalkDir(root.FS(), baseRel, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			unreadable = true
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		relToBase, _ := filepath.Rel(filepath.FromSlash(baseRel), filepath.FromSlash(name))
		relToBase = filepath.ToSlash(relToBase)
		if entry.IsDir() {
			if name == baseRel {
				return nil
			}
			if isGitMetadataPath(filepath.ToSlash(name)) {
				return fs.SkipDir
			}
			if skip, matchErr := matcher.excluded(relToBase); matchErr != nil {
				return matchErr
			} else if skip {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 || isGitMetadataPath(filepath.ToSlash(name)) {
			return nil
		}
		if skip, matchErr := matcher.excluded(relToBase); matchErr != nil {
			return matchErr
		} else if skip {
			return nil
		}
		matched, matchErr := matcher.included(relToBase)
		if matchErr != nil {
			return matchErr
		}
		if matched {
			entries = append(entries, filepath.ToSlash(name))
			if len(entries) >= maxSearchRows {
				capped = true
				return fs.SkipAll
			}
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, fmt.Errorf("glob: %w", ctx.Err())
		}
		return nil, nil, fmt.Errorf("glob: %w", err)
	}
	sort.Strings(entries)
	var incomplete []string
	if capped {
		incomplete = append(incomplete, "files")
	}
	if unreadable {
		incomplete = append(incomplete, "unreadable")
	}
	return entries, incomplete, nil
}
