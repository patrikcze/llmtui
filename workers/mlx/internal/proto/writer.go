// Package proto implements a mutex-serialized JSON-lines writer for
// llmtui-mlx-worker's private protocol stdout pipe.
package proto

import (
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// Writer serializes complete newline-terminated JSON protocol frames to out.
// Concurrent callers (the stdin request loop and the active generation
// goroutine) can write safely without interleaving frames, even when a single
// frame exceeds the OS pipe atomic-write size (PIPE_BUF) or triggers short
// writes.
type Writer struct {
	mu   sync.Mutex
	out  io.Writer
	diag io.Writer
}

// NewWriter returns a Writer sending JSON-lines frames to out and logging
// encode/write failures to diag (may be nil).
func NewWriter(out, diag io.Writer) *Writer {
	return &Writer{out: out, diag: diag}
}

// WriteEvent marshals v as one JSON object terminated by '\n' and writes the
// entire frame under a mutex. Encode errors do not touch out. Write failures
// are logged to diag (never back to out, avoiding recursion/deadlock) and
// returned to the caller.
func (w *Writer) WriteEvent(v any) error {
	if w == nil || w.out == nil {
		return io.ErrClosedPipe
	}
	data, err := json.Marshal(v)
	if err != nil {
		w.logDiag("encode: %v", err)
		return err
	}
	frame := append(data, '\n')

	w.mu.Lock()
	err = writeAll(w.out, frame)
	w.mu.Unlock()
	if err != nil {
		w.logDiag("write protocol frame: %v", err)
		return err
	}
	return nil
}

func (w *Writer) logDiag(format string, args ...any) {
	if w.diag != nil {
		_, _ = fmt.Fprintf(w.diag, format+"\n", args...)
	}
}

// writeAll loops until the entire buffer is written or the underlying writer
// returns an error, preventing partial frames from interleaving on short writes.
func writeAll(w io.Writer, buf []byte) error {
	for len(buf) > 0 {
		n, err := w.Write(buf)
		if n > 0 {
			buf = buf[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
