// Command mlx-poc drives llmtui-mlx-worker through the Phase 1 proof-of-concept
// scenarios and prints a JSON report. It is pure Go (no cgo) and talks to the
// worker only through its stdio protocol, as llmtui will.
//
//	go run ./cmd/mlx-poc -runtime DIR -store DIR -model NAME
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type event struct {
	Event              string          `json:"event"`
	ID                 string          `json:"id"`
	Kind               string          `json:"kind"`
	Text               string          `json:"text"`
	Call               json.RawMessage `json:"call"`
	PromptTokens       int             `json:"prompt_tokens"`
	CachedPromptTokens *int            `json:"cached_prompt_tokens"`
	CompletionTokens   int             `json:"completion_tokens"`
	DoneReason         string          `json:"done_reason"`
	PromptMillis       float64         `json:"prompt_ms"`
	EvalMillis         float64         `json:"eval_ms"`
	FirstTokenMillis   float64         `json:"first_token_ms"`
	Memory             json.RawMessage `json:"memory"`
	Code               string          `json:"code"`
	Message            string          `json:"message"`
	ContextLength      int             `json:"context_length"`
	UsageKnown         bool            `json:"usage_known"`
	LoadMillis         int64           `json:"load_ms"`
	MLXVersion         string          `json:"mlx_version"`
}

type worker struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	events chan event
	exited chan error
}

func start(runtimeDir, store, model string) (*worker, error) {
	cmd := exec.Command(filepath.Join(runtimeDir, "llmtui-mlx-worker"), "serve", "--model", model)
	cmd.Dir = runtimeDir
	cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=/usr/bin:/bin", "OLLAMA_MODELS=" + store}
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	w := &worker{cmd: cmd, stdin: stdin, events: make(chan event, 1024), exited: make(chan error, 1)}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for sc.Scan() {
			var e event
			if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
				e = event{Event: "protocol_error", Message: sc.Text()}
			}
			w.events <- e
		}
		close(w.events)
		w.exited <- cmd.Wait()
	}()
	return w, nil
}

func (w *worker) send(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.stdin.Write(append(data, '\n'))
	return err
}

func (w *worker) next(timeout time.Duration) (event, error) {
	select {
	case e, ok := <-w.events:
		if !ok {
			return event{}, errors.New("worker closed its stdout")
		}
		return e, nil
	case <-time.After(timeout):
		return event{}, fmt.Errorf("no event within %s", timeout)
	}
}

type result struct {
	Name        string            `json:"name"`
	OK          bool              `json:"ok"`
	Note        string            `json:"note,omitempty"`
	Text        string            `json:"text,omitempty"`
	Reasoning   string            `json:"reasoning,omitempty"`
	ToolCalls   []json.RawMessage `json:"tool_calls,omitempty"`
	Deltas      int               `json:"deltas"`
	Done        *event            `json:"done,omitempty"`
	WallMillis  int64             `json:"wall_ms"`
	CancelMilli int64             `json:"cancel_to_done_ms,omitempty"`
}

// run sends one generate request and collects events until done/error.
// cancelAfter > 0 sends a cancel once that many deltas arrived.
func (w *worker) run(name string, req map[string]any, cancelAfter int) result {
	id := name
	req["op"], req["id"] = "generate", id
	started := time.Now()
	r := result{Name: name}
	if err := w.send(req); err != nil {
		r.Note = err.Error()
		return r
	}
	var cancelAt time.Time
	var sb, rb strings.Builder
	for {
		e, err := w.next(5 * time.Minute)
		if err != nil {
			r.Note = err.Error()
			break
		}
		if e.ID != id {
			continue
		}
		switch e.Event {
		case "delta":
			r.Deltas++
			if e.Kind == "reasoning" {
				rb.WriteString(e.Text)
			} else {
				sb.WriteString(e.Text)
			}
			if cancelAfter > 0 && r.Deltas == cancelAfter && cancelAt.IsZero() {
				cancelAt = time.Now()
				_ = w.send(map[string]any{"op": "cancel", "id": id})
			}
			continue
		case "tool_call":
			r.ToolCalls = append(r.ToolCalls, e.Call)
			continue
		case "done":
			ev := e
			r.Done = &ev
			r.OK = true
		case "error":
			r.Note = e.Code + ": " + e.Message
		}
		break
	}
	if !cancelAt.IsZero() {
		r.CancelMilli = time.Since(cancelAt).Milliseconds()
	}
	r.Text, r.Reasoning = sb.String(), rb.String()
	r.WallMillis = time.Since(started).Milliseconds()
	return r
}

// chat streams one answer to the terminal: answer text to stdout, reasoning
// and statistics to stderr.
func chat(runtimeDir, store, model, system, prompt string, maxTokens int, temperature float64) int {
	w, err := start(runtimeDir, store, model)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		_ = w.stdin.Close()
		for range w.events {
		}
		<-w.exited
	}()
	ready, err := w.next(3 * time.Minute)
	if err != nil || ready.Event != "ready" {
		fmt.Fprintln(os.Stderr, "worker not ready:", err, ready.Message)
		return 1
	}
	fmt.Fprintf(os.Stderr, "[model %s, MLX %s, loaded in %d ms]\n", model, ready.MLXVersion, ready.LoadMillis)
	var messages []map[string]any
	if system != "" {
		messages = append(messages, map[string]any{"role": "system", "content": system})
	}
	messages = append(messages, map[string]any{"role": "user", "content": prompt})
	if err := w.send(map[string]any{"op": "generate", "id": "chat", "messages": messages,
		"options": map[string]any{"temperature": temperature, "num_predict": maxTokens}}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	started := time.Now()
	for {
		e, err := w.next(10 * time.Minute)
		if err != nil {
			fmt.Fprintln(os.Stderr, "\n", err)
			return 1
		}
		switch e.Event {
		case "delta":
			if e.Kind == "reasoning" {
				fmt.Fprint(os.Stderr, e.Text)
			} else {
				fmt.Print(e.Text)
			}
		case "tool_call":
			fmt.Printf("\n[tool call] %s\n", e.Call)
		case "error":
			fmt.Fprintf(os.Stderr, "\nerror %s: %s\n", e.Code, e.Message)
			return 1
		case "done":
			tps := 0.0
			if e.EvalMillis > 0 {
				tps = float64(e.CompletionTokens) / (e.EvalMillis / 1000)
			}
			fmt.Fprintf(os.Stderr, "\n[%s: %d prompt + %d completion tokens, first token %.0f ms, %.1f tok/s, wall %d ms]\n",
				e.DoneReason, e.PromptTokens, e.CompletionTokens, e.FirstTokenMillis, tps, time.Since(started).Milliseconds())
			return 0
		}
	}
}

func main() {
	runtimeDir := flag.String("runtime", "", "runtime directory")
	store := flag.String("store", "", "model store (OLLAMA_MODELS)")
	model := flag.String("model", "", "imported model name")
	prompt := flag.String("prompt", "", "chat mode: send this prompt, stream the answer, and exit (skips the scenario suite)")
	system := flag.String("system", "", "chat mode: optional system prompt")
	maxTokens := flag.Int("max", 512, "chat mode: maximum generated tokens")
	temperature := flag.Float64("temp", 0.7, "chat mode: sampling temperature")
	flag.Parse()
	if *runtimeDir == "" || *store == "" || *model == "" {
		fmt.Fprintln(os.Stderr, "usage: mlx-poc -runtime DIR -store DIR -model NAME [-prompt TEXT [-system TEXT] [-max N] [-temp T]]")
		os.Exit(2)
	}
	if *prompt != "" {
		os.Exit(chat(*runtimeDir, *store, *model, *system, *prompt, *maxTokens, *temperature))
	}

	report := map[string]any{}
	startedAt := time.Now()
	w, err := start(*runtimeDir, *store, *model)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ready, err := w.next(3 * time.Minute)
	if err != nil || ready.Event != "ready" {
		fmt.Fprintln(os.Stderr, "worker not ready:", err, ready.Event, ready.Message)
		os.Exit(1)
	}
	report["ready"] = ready
	report["spawn_to_ready_ms"] = time.Since(startedAt).Milliseconds()

	greedy := map[string]any{"temperature": 0, "num_predict": 128}
	f := false
	var results []result

	results = append(results, w.run("basic", map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "Write a haiku about autumn leaves."}},
		"think":    f, "options": greedy,
	}, 0))

	results = append(results, w.run("cancel", map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "Count from 1 to 400, one number per line."}},
		"think":    f, "options": map[string]any{"temperature": 0, "num_predict": 2000},
	}, 20))

	results = append(results, w.run("after_cancel", map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "Reply with exactly: ready"}},
		"think":    f, "options": greedy,
	}, 0))

	results = append(results, w.run("multi_turn_system", map[string]any{
		"messages": []map[string]any{
			{"role": "system", "content": "You are terse. Answer in at most five words."},
			{"role": "user", "content": "My name is Ada."},
			{"role": "assistant", "content": "Nice to meet you, Ada."},
			{"role": "user", "content": "What is my name?"},
		},
		"think": f, "options": greedy,
	}, 0))

	results = append(results, w.run("utf8", map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "Napiš česky jednu větu o kočce a přidej emoji 🐱."}},
		"think":    f, "options": greedy,
	}, 0))

	results = append(results, w.run("length_limit", map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "Describe the ocean in detail."}},
		"think":    f, "options": map[string]any{"temperature": 0, "num_predict": 16},
	}, 0))

	results = append(results, w.run("stop_sequence", map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "List the numbers 1 to 10 separated by commas."}},
		"think":    f, "options": map[string]any{"temperature": 0, "num_predict": 64, "stop": []string{"5"}},
	}, 0))

	weather := []map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name":        "get_weather",
			"description": "Get the current weather for a city.",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"city": map[string]any{"type": "string", "description": "City name"}},
				"required":   []string{"city"},
			},
		},
	}}
	toolTurn := w.run("tool_call", map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "What is the weather in Prague right now? Use the tool."}},
		"tools":    weather, "think": f, "options": greedy,
	}, 0)
	results = append(results, toolTurn)
	if len(toolTurn.ToolCalls) > 0 {
		var call map[string]any
		_ = json.Unmarshal(toolTurn.ToolCalls[0], &call)
		results = append(results, w.run("tool_result_followup", map[string]any{
			"messages": []map[string]any{
				{"role": "user", "content": "What is the weather in Prague right now? Use the tool."},
				{"role": "assistant", "content": "", "tool_calls": []any{call}},
				{"role": "tool", "tool_name": "get_weather", "content": `{"city":"Prague","temp_c":3,"condition":"light snow"}`},
			},
			"tools": weather, "think": f, "options": greedy,
		}, 0))
	}

	results = append(results, w.run("no_tool_needed", map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "What is 2 + 2? Answer with the number only."}},
		"tools":    weather, "think": f, "options": greedy,
	}, 0))

	results = append(results, w.run("reasoning", map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "Is 91 a prime number? Answer yes or no."}},
		"think":    true, "options": map[string]any{"temperature": 0, "num_predict": 512},
	}, 0))

	results = append(results, w.run("repeat_basic", map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "Write a haiku about autumn leaves."}},
		"think":    f, "options": greedy,
	}, 0))

	report["results"] = results

	// Clean shutdown: closing stdin must end the worker promptly.
	closeAt := time.Now()
	_ = w.stdin.Close()
	for range w.events {
	}
	select {
	case err := <-w.exited:
		report["shutdown_ms"] = time.Since(closeAt).Milliseconds()
		report["shutdown_err"] = fmt.Sprint(err)
	case <-time.After(30 * time.Second):
		_ = w.cmd.Process.Kill()
		report["shutdown_err"] = "timeout; killed"
	}

	// Crash detection: a worker killed mid-generation must surface as an
	// exit the client sees, not a hang.
	w2, err := start(*runtimeDir, *store, *model)
	if err == nil {
		if e, err := w2.next(3 * time.Minute); err == nil && e.Event == "ready" {
			_ = w2.send(map[string]any{"op": "generate", "id": "k", "messages": []map[string]any{{"role": "user", "content": "Count to 500."}}, "think": f, "options": map[string]any{"num_predict": 2000}})
			_, _ = w2.next(time.Minute)
			killAt := time.Now()
			_ = w2.cmd.Process.Signal(syscall.SIGKILL)
			for range w2.events {
			}
			werr := <-w2.exited
			report["kill_detect_ms"] = time.Since(killAt).Milliseconds()
			report["kill_exit"] = fmt.Sprint(werr)
		}
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(report)
}
