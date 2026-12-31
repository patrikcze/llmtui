package openai

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/testutil"
)

func TestErrorInsideTheStreamEndsIt(t *testing.T) {
	const (
		content = `data: {"choices":[{"delta":{"content":"The answer"}}]}` + "\n\n"
		call    = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"write_file","arguments":"{}"}}]}}]}` + "\n\n"
		stop    = `data: {"choices":[{"delta":{"content":" more"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	)
	for name, tc := range map[string]struct {
		body, text, err string
	}{
		"object after content":       {content + `data: {"error":{"message":"out of memory","code":500}}` + "\n\n" + stop, "The answer", "out of memory"},
		"object after a call":        {call + `data: {"error":{"message":"out of memory"}}` + "\n\n" + stop, "", "out of memory"},
		"before any content":         {`data: {"error":"model not loaded"}` + "\n\ndata: [DONE]\n\n", "", "model not loaded"},
		"unknown shape":              {content + `data: {"error":{"kind":"overloaded"}}` + "\n\n" + stop, "The answer", "overloaded"},
		"in the same chunk as text":  {`data: {"choices":[{"delta":{"content":"x"}}],"error":{"message":"bad"}}` + "\n\n" + stop, "", "bad"},
		"error field of old servers": {content + `error: {"message":"slot failed"}` + "\n\n" + stop, "The answer", "slot failed"},
		"empty error field":          {content + "error:\n\n" + stop, "The answer more", ""},
		"null error field":           {content + "error: null\n\n" + stop, "The answer more", ""},
		"null is no error":           {strings.Replace(content, `{"choices"`, `{"error":null,"choices"`, 1) + stop, "The answer more", ""},
	} {
		t.Run(name, func(t *testing.T) {
			srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			events, err := New("test", srv.URL+"/v1", "").Chat(context.Background(), provider.ChatRequest{Model: "m", Stream: true})
			if err != nil {
				t.Fatal(err)
			}
			var text strings.Builder
			var terminal []provider.ChatEvent
			for ev := range events {
				switch ev.Type {
				case provider.EventDelta:
					text.WriteString(ev.Delta)
				case provider.EventDone, provider.EventError:
					terminal = append(terminal, ev)
				}
			}
			if text.String() != tc.text || len(terminal) != 1 {
				t.Fatalf("text %q, %d terminal events", text.String(), len(terminal))
			}
			if tc.err == "" {
				if terminal[0].Type != provider.EventDone {
					t.Errorf("ended with %v", terminal[0].Err)
				}
			} else if terminal[0].Type != provider.EventError || !strings.Contains(terminal[0].Err.Error(), tc.err) || len(terminal[0].ToolCalls) != 0 {
				t.Errorf("ended with %+v, want an error about %q", terminal[0], tc.err)
			}
		})
	}
}

func TestErrorInAWholeResponse(t *testing.T) {
	srv := testutil.NewHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"half"}}],"error":{"message":"out of memory"}}`)
	}))
	events, err := New("test", srv.URL+"/v1", "").Chat(context.Background(), provider.ChatRequest{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	text, _, err := collect(t, events)
	if text != "" || err == nil || !strings.Contains(err.Error(), "out of memory") {
		t.Fatalf("text %q, err %v", text, err)
	}
}
