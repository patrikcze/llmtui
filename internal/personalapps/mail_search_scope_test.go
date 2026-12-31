package personalapps

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

// opRecorder is a Mail bridge that notes what it was asked to do.
type opRecorder struct {
	ops     []string
	matches []bridgeMessage
}

func (r *opRecorder) run(_ context.Context, request []byte) ([]byte, error) {
	var req bridgeRequest
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, err
	}
	r.ops = append(r.ops, req.Op)
	resp := bridgeResponse{Version: bridgeVersion, Op: req.Op}
	switch req.Op {
	case "accounts":
		resp.Accounts = []bridgeAccount{{ID: testAccount, Name: "Work"}}
	case "mailboxes":
		resp.Mailboxes = []bridgeMailbox{{Name: "INBOX", PathSegment: "INBOX"}, {Name: "Archive", PathSegment: "Archive"}}
	case "search":
		resp.Page = &bridgePage{Messages: r.matches, Scanned: len(r.matches), Complete: true}
	}
	return json.Marshal(resp)
}

func TestAccountSearchRespectsAnExcludedInbox(t *testing.T) {

	match := bridgeMessage{AccountID: testAccount, Path: []string{"INBOX"}, NativeID: "1", Subject: "synthetic", Received: "2026-09-05T10:00:00Z"}
	search := func(allowed string, matches ...bridgeMessage) (string, []string) {
		bridge := &opRecorder{matches: matches}
		f := newFixture(t, func(o *Options) {
			o.Mail = newJXAMailBackend(bridge)
			o.Scope.AllowedMailboxes = []MailboxScope{{AccountID: testAccount, Path: []string{allowed}}}
		})
		res := f.run(t, `{"operation":"mail_search","arguments":{"account_ids":["`+string(f.accountHandle(t))+`"]}}`)
		text, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		return string(text), bridge.ops
	}

	with, ops := search("Archive", match)
	without, _ := search("Archive")
	if slices.Contains(ops, "search") {
		t.Errorf("the excluded Inbox was searched: %v", ops)
	}
	if with != without {
		t.Errorf("the answer tells whether something matched:\n%s\n%s", with, without)
	}
	if _, ops := search("INBOX", match); !slices.Contains(ops, "search") {
		t.Errorf("an allowed Inbox was not searched: %v", ops)
	}
}
