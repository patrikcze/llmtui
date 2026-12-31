package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf8"
)

func TestGrepSearchesWholeLines(t *testing.T) {
	for name, tc := range map[string]struct {
		text    string
		pattern string
		matches int64
	}{
		"after 16 KiB":                {strings.Repeat("x", 20<<10) + "needle", "needle", 1},
		"across a buffer boundary":    {strings.Repeat("x", 32<<10-3) + "needle" + strings.Repeat("y", 40<<10), "needle", 1},
		"at the very end of 400 KiB":  {strings.Repeat("příliš ", 50<<10) + "needle\nnext\n", "needle$", 1},
		"regexp spanning a long line": {"start" + strings.Repeat("x", 100<<10) + "end\n", "^start.*end$", 1},
		"truly absent":                {strings.Repeat("x", 100<<10) + "\n", "needle", 0},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeSearchFixture(t, root, "min.js", tc.text)
			res := NewRunner(root, 1024).Execute(Call{Tool: ToolGrep, Body: tc.pattern})
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			search := res.Meta.Search
			if search.MatchesReturned != tc.matches || search.MatchesTotal == nil || *search.MatchesTotal != tc.matches || !res.Meta.Coverage.SourceComplete {
				t.Fatalf("search = %+v, coverage = %+v", search, res.Meta.Coverage)
			}
			if tc.matches > 0 && (search.TextComplete || !strings.Contains(res.Output, "shortened")) {
				t.Error("a shortened line is not marked as such")
			}
			if tc.pattern == "needle" && tc.matches > 0 && !strings.Contains(res.Output, "needle") {
				t.Error("the shown part of the line leaves the match out")
			}
			if len(res.Output) > maxSearchLineBytes+200 || !utf8.ValidString(res.Output) {
				t.Errorf("output has %d bytes, valid %v", len(res.Output), utf8.ValidString(res.Output))
			}
		})
	}
}

func TestGrepStoresExactByteRanges(t *testing.T) {
	const source = "žluťoučký needle\r\nskip\n\nthe needle\nlast needle"
	root := t.TempDir()
	writeSearchFixture(t, root, "a.txt", source)
	res := NewRunner(root, 64).Execute(Call{Tool: ToolGrep, Body: "needle", SearchContext: 1})
	if res.Err != nil || len(res.Captures) != 1 {
		t.Fatalf("err = %v, %d captures", res.Err, len(res.Captures))
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(string(res.Captures[0].Body)), "\n") {
		var row searchRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		got = append(got, source[row.StartByte:row.EndByte])
	}
	if want := []string{"žluťoučký needle\r\n", "the needle\n", "last needle"}; !slices.Equal(got, want) {
		t.Fatalf("ranges give %q, want %q", got, want)
	}
}

// brokenDirFS cannot list one of its directories.
type brokenDirFS struct {
	fstest.MapFS
	broken string
}

func (b brokenDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == b.broken {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: errors.New("injected")}
	}
	return b.MapFS.ReadDir(name)
}

func TestUnreadableDirectoryMakesASearchPartial(t *testing.T) {
	tree := fstest.MapFS{"a.txt": {Data: []byte("x")}, "locked/b.txt": {Data: []byte("x")}, "open/c.txt": {Data: []byte("x")}}
	for broken, want := range map[string][]string{
		"locked": {"a.txt", "open/c.txt"},
		"none":   {"a.txt", "locked/b.txt", "open/c.txt"},
		".":      nil,
	} {
		stats := newSearchScanStats()
		paths, err := collectSearchPaths(t.Context(), brokenDirFS{tree, broken}, ".", ".", "", &stats)
		slices.Sort(paths)
		if err != nil || !slices.Equal(paths, want) {
			t.Errorf("%s: paths %v, err %v", broken, paths, err)
		}
		if stats.complete != (broken == "none") || (stats.skipped["unreadable"] == 1) != (broken != "none") {
			t.Errorf("%s: complete %v, skipped %v", broken, stats.complete, stats.skipped)
		}
	}
}

func TestSearchNamesAnUnreadableDirectory(t *testing.T) {
	root := t.TempDir()
	writeSearchFixture(t, root, "a.txt", "needle\n")
	writeSearchFixture(t, root, "locked/b.txt", "needle\n")
	locked := filepath.Join(root, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("this user can read the directory anyway")
	}
	r := NewRunner(root, 64)
	for _, call := range []Call{
		{Tool: ToolGrep, Body: "needle"}, {Tool: ToolGrep, Body: "absent"},
		{Tool: ToolGlob, Body: "*.txt"}, {Tool: ToolGlob, Body: "*.none"},
	} {
		res := r.Execute(call)
		if res.Err != nil || res.Meta.Outcome != OutcomePartial || res.Meta.Coverage.SourceComplete || res.Meta.Search.MatchesTotal != nil {
			t.Errorf("%s %s: err %v, outcome %s, %+v", call.Tool, call.Body, res.Err, res.Meta.Outcome, res.Meta.Coverage)
		}
		if !slices.Contains(res.Meta.Coverage.Reasons, "unreadable") || !strings.Contains(res.Output, "unreadable") {
			t.Errorf("%s %s: reasons %v, output %q", call.Tool, call.Body, res.Meta.Coverage.Reasons, res.Output)
		}
	}
}

func TestReadRangeCountsALineThatFillsTheBuffer(t *testing.T) {
	const buffer = 32 << 10
	for _, size := range []int{buffer - 1, buffer, buffer + 1, 2 * buffer, 3*buffer + 1} {
		for _, prefix := range []string{"", "first\n"} {
			for _, end := range []string{"", "\n"} {
				t.Run(fmt.Sprintf("%d bytes %q %q", size, prefix, end), func(t *testing.T) {
					root := t.TempDir()
					writeSearchFixture(t, root, "one.txt", prefix+strings.Repeat("a", size)+end)
					lines := int64(1 + strings.Count(prefix, "\n"))
					res := NewRunner(root, 512).Execute(Call{Tool: ToolReadFile, Path: "one.txt", Offset: int(lines), Limit: 5})
					if res.Err != nil {
						t.Fatal(res.Err)
					}
					cov := res.Meta.Coverage
					if cov.TotalLines == nil || *cov.TotalLines != lines || res.Meta.Outcome != OutcomeOK {
						t.Errorf("coverage = %+v, outcome %s", cov, res.Meta.Outcome)
					}
					if got := strings.Count(res.Output, "a"); got < size {
						t.Errorf("%d of %d bytes returned", got, size)
					}
				})
			}
		}
	}
}

func TestEditRefusesOverlappingMatches(t *testing.T) {
	for name, tc := range map[string]struct {
		edits []EditPair
		want  string // resulting text, "" when refused
	}{
		"overlapping":            {[]EditPair{{OldText: "ana", NewText: "X"}}, ""},
		"separate":               {[]EditPair{{OldText: "an", NewText: "X"}}, ""},
		"empty":                  {[]EditPair{{OldText: "", NewText: "X"}}, ""},
		"unique":                 {[]EditPair{{OldText: "ban", NewText: "X"}}, "Xana\n"},
		"second of a batch":      {[]EditPair{{OldText: "ban", NewText: "aban"}, {OldText: "ana", NewText: "X"}}, ""},
		"unique after the first": {[]EditPair{{OldText: "ban", NewText: "c"}, {OldText: "ana", NewText: "X"}}, "cX\n"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeSearchFixture(t, root, "a.txt", "banana\n")
			call := Call{Tool: ToolEditFile, Path: "a.txt"}
			call.EditCount = copy(call.Edits[:], tc.edits)
			res := NewRunner(root, 64).Execute(call)
			data, err := os.ReadFile(filepath.Join(root, "a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if res.Err == nil || string(data) != "banana\n" {
					t.Fatalf("err = %v, file = %q", res.Err, data)
				}
			} else if res.Err != nil || string(data) != tc.want {
				t.Fatalf("err = %v, file = %q", res.Err, data)
			}
		})
	}
}

func TestFinalNewlineIsAChange(t *testing.T) {
	for name, tc := range map[string]struct {
		before, after string
		effect        Effect
		shown         string
	}{
		"added":           {"a\nb", "a\nb\n", EffectChanged, "final newline added"},
		"removed":         {"a\nb\n", "a\nb", EffectChanged, "final newline removed"},
		"added with text": {"a\nb", "a\nc\n", EffectChanged, "final newline added"},
		"crlf added":      {"a\r\nb", "a\r\nb\r\n", EffectChanged, "final newline added"},
		"only a newline":  {"", "\n", EffectChanged, "added 1 line"},
		"same":            {"a\nb\n", "a\nb\n", EffectUnchanged, "no changes"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeSearchFixture(t, root, "a.txt", tc.before)
			res := NewRunner(root, 64).Execute(Call{Tool: ToolWriteFile, Path: "a.txt", Body: tc.after})
			data, err := os.ReadFile(filepath.Join(root, "a.txt"))
			if res.Err != nil || err != nil || string(data) != tc.after {
				t.Fatalf("err = %v / %v, file = %q", res.Err, err, data)
			}
			if res.Meta.Effect != tc.effect || !strings.Contains(res.Diff, tc.shown) {
				t.Fatalf("effect = %s, diff = %q", res.Meta.Effect, res.Diff)
			}
		})
	}
}
