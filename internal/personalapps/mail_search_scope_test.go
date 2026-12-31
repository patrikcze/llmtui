package personalapps

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// opRecorder is a Mail bridge that notes what it was asked to do.
type opRecorder struct {
	ops     []string
	matches []bridgeMessage
	// boxes replaces the folders of the account.
	boxes []bridgeMailbox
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
		if r.boxes != nil {
			resp.Mailboxes = r.boxes
		}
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

// Two folders with one name cannot be told apart later, so neither can be
// chosen, and the answer says so without naming one out of scope.
func TestFoldersWithTheSameNameCannotBeChosen(t *testing.T) {
	list := func(allowed ...string) Result {
		bridge := &opRecorder{boxes: []bridgeMailbox{{Name: "Work"}, {Name: "Work"}, {Name: "Archive", PathSegment: "Archive"}}}
		f := newFixture(t, func(o *Options) {
			o.Mail = newJXAMailBackend(bridge)
			for _, name := range allowed {
				o.Scope.AllowedMailboxes = append(o.Scope.AllowedMailboxes, MailboxScope{AccountID: testAccount, Path: []string{name}})
			}
		})
		return f.run(t, `{"operation":"mail_mailboxes","arguments":{"account_id":"`+string(f.accountHandle(t))+`"}}`)
	}

	all := list()
	views, _ := all.Data.(map[string]any)["mailboxes"].([]MailboxView)
	if len(views) != 1 || views[0].Name != "Archive" {
		t.Errorf("folders that can be chosen: %+v", views)
	}
	if len(all.Warnings) != 1 || !strings.Contains(all.Warnings[0], "2 mailboxes") {
		t.Errorf("warnings %q", all.Warnings)
	}
	scoped := list("Archive")
	if len(scoped.Warnings) != 0 || scoped.Coverage.Scanned != 1 || !scoped.Coverage.Complete {
		t.Errorf("the answer tells about folders out of scope: %q %+v", scoped.Warnings, scoped.Coverage)
	}
}

func TestAccountSearchRefusesAnAmbiguousInbox(t *testing.T) {
	for name, boxes := range map[string][]bridgeMailbox{
		"same name":      {{Name: "INBOX"}, {Name: "INBOX"}},
		"different case": {{Name: "Inbox", PathSegment: "Inbox"}, {Name: "INBOX", PathSegment: "INBOX"}},
	} {
		t.Run(name, func(t *testing.T) {
			bridge := &opRecorder{boxes: boxes}
			f := newFixture(t, func(o *Options) { o.Mail = newJXAMailBackend(bridge) })
			res := f.run(t, `{"operation":"mail_search","arguments":{"account_ids":["`+string(f.accountHandle(t))+`"]}}`)
			if res.Status == StatusOK || slices.Contains(bridge.ops, "search") {
				t.Errorf("status %s, bridge calls %v", res.Status, bridge.ops)
			}
		})
	}
}
