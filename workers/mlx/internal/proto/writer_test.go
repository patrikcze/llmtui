package proto

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type testEvent struct {
	Event string `json:"event"`
	ID    string `json:"id,omitempty"`
	Seq   int    `json:"seq,omitempty"`
	Text  string `json:"text,omitempty"`
	Code  string `json:"code,omitempty"`
}

// shortWriter simulates a writer that accepts at most chunk bytes per Write
// call, verifying that frames do not interleave across short writes.
type shortWriter struct {
	chunk int
	buf   bytes.Buffer
}

func (s *shortWriter) Write(p []byte) (int, error) {
	if len(p) > s.chunk {
		p = p[:s.chunk]
	}
	return s.buf.Write(p)
}

func TestWriterConcurrentLargeFramesOnOSPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	var diag bytes.Buffer
	pw := NewWriter(w, &diag)

	const (
		genDeltas   = 40
		renderCount = 20
		errCount    = 20
	)
	largePayload := strings.Repeat("A", 16*1024) // 16 KiB > 4 KiB macOS PIPE_BUF

	doneRead := make(chan []testEvent, 1)
	readErr := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		var got []testEvent
		for sc.Scan() {
			var ev testEvent
			if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
				readErr <- err
				return
			}
			got = append(got, ev)
		}
		if err := sc.Err(); err != nil {
			readErr <- err
			return
		}
		doneRead <- got
	}()

	var wg sync.WaitGroup
	// Generation goroutine: sequential deltas then terminal done.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < genDeltas; i++ {
			if err := pw.WriteEvent(testEvent{Event: "delta", ID: "g1", Seq: i, Text: largePayload}); err != nil {
				t.Errorf("delta %d: %v", i, err)
			}
		}
		if err := pw.WriteEvent(testEvent{Event: "done", ID: "g1", Seq: genDeltas}); err != nil {
			t.Errorf("done: %v", err)
		}
	}()
	// Concurrent render responses from stdin loop.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < renderCount; i++ {
			if err := pw.WriteEvent(testEvent{Event: "rendered", ID: "r", Seq: i, Text: largePayload}); err != nil {
				t.Errorf("render %d: %v", i, err)
			}
		}
	}()
	// Concurrent error events from stdin loop (e.g. busy/bad_request).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < errCount; i++ {
			if err := pw.WriteEvent(testEvent{Event: "error", ID: "e", Seq: i, Code: "busy"}); err != nil {
				t.Errorf("error %d: %v", i, err)
			}
		}
	}()

	wg.Wait()
	_ = w.Close()

	select {
	case err := <-readErr:
		t.Fatalf("corrupted JSON frame: %v", err)
	case got := <-doneRead:
		wantTotal := genDeltas + 1 + renderCount + errCount
		if len(got) != wantTotal {
			t.Fatalf("events = %d, want %d", len(got), wantTotal)
		}
		// Verify g1 deltas arrived strictly in order before terminal done.
		lastSeq := -1
		sawDone := false
		for _, ev := range got {
			if ev.ID != "g1" {
				continue
			}
			if sawDone {
				t.Fatalf("received event %+v after terminal done", ev)
			}
			if ev.Event == "done" {
				if lastSeq != genDeltas-1 {
					t.Fatalf("done arrived after seq %d, want %d", lastSeq, genDeltas-1)
				}
				sawDone = true
				continue
			}
			if ev.Seq != lastSeq+1 {
				t.Fatalf("out-of-order delta seq %d after %d", ev.Seq, lastSeq)
			}
			lastSeq = ev.Seq
		}
		if !sawDone {
			t.Fatal("missing terminal done event")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out reading frames")
	}
	if diag.Len() != 0 {
		t.Fatalf("unexpected diagnostic output: %q", diag.String())
	}
}

func TestWriterHandlesShortWritesWithoutInterleaving(t *testing.T) {
	sw := &shortWriter{chunk: 13}
	pw := NewWriter(sw, nil)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if err := pw.WriteEvent(testEvent{Event: "delta", ID: "g", Seq: id*100 + i, Text: strings.Repeat("x", 120)}); err != nil {
					t.Errorf("write: %v", err)
				}
			}
		}(g)
	}
	wg.Wait()

	sc := bufio.NewScanner(&sw.buf)
	count := 0
	for sc.Scan() {
		var ev testEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("line %d corrupted: %v (%q)", count, err, sc.Text())
		}
		count++
	}
	if count != 160 {
		t.Fatalf("parsed %d lines, want 160", count)
	}
}

type failWriter struct{ err error }

func (f failWriter) Write([]byte) (int, error) { return 0, f.err }

func TestWriterHandlesErrorsAndBackpressureClose(t *testing.T) {
	t.Run("write error logs to diag and returns error", func(t *testing.T) {
		var diag bytes.Buffer
		pw := NewWriter(failWriter{err: errors.New("broken pipe")}, &diag)
		if err := pw.WriteEvent(testEvent{Event: "done"}); err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(diag.String(), "broken pipe") {
			t.Fatalf("diag = %q", diag.String())
		}
	})

	t.Run("marshal error does not write to out", func(t *testing.T) {
		var out, diag bytes.Buffer
		pw := NewWriter(&out, &diag)
		if err := pw.WriteEvent(make(chan int)); err == nil {
			t.Fatal("expected marshal error")
		}
		if out.Len() != 0 {
			t.Fatalf("out received %d bytes on marshal error", out.Len())
		}
		if !strings.Contains(diag.String(), "encode:") {
			t.Fatalf("diag = %q", diag.String())
		}
	})

	t.Run("closing pipe reader unblocks writer under backpressure", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		pw := NewWriter(w, io.Discard)
		big := testEvent{Event: "delta", Text: strings.Repeat("Z", 32*1024)}

		errCh := make(chan error, 1)
		go func() {
			for i := 0; i < 64; i++ {
				if err := pw.WriteEvent(big); err != nil {
					errCh <- err
					return
				}
			}
			errCh <- nil
		}()

		// Give the writer time to fill the kernel pipe buffer, then close reader.
		time.Sleep(30 * time.Millisecond)
		_ = r.Close()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("expected write error after pipe reader closed")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("writer hung after pipe reader closed")
		}
	})
}
