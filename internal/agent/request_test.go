package agent

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRunKeepsTheWholeRequestAndStoresAnExcerpt(t *testing.T) {
	const question = "\nŘekni mi, co znamená závěr?"
	for _, size := range []int{MaxStoredRequestBytes - 1, MaxStoredRequestBytes, MaxStoredRequestBytes + 1, 5 * MaxStoredRequestBytes} {
		request := "The document:\n" + strings.Repeat("ž", (size-len(question)-14)/2)
		request += strings.Repeat("x", size-len(request)-len(question)) + question
		run, err := NewRun("r1", request, DefaultLimits(), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if run.Request != request {
			t.Fatalf("%d bytes: the request changed", size)
		}
		store := NewFileStore(t.TempDir(), 0, 0)
		if err := store.Save(context.Background(), run); err != nil {
			t.Fatal(err)
		}
		saved, err := store.Load(context.Background(), "r1")
		if err != nil {
			t.Fatal(err)
		}
		if shortened := size > MaxStoredRequestBytes; saved.RequestShortened != shortened || (saved.Request == request) == shortened {
			t.Errorf("%d bytes: shortened = %v", size, saved.RequestShortened)
		}
		if len(saved.Request) > MaxStoredRequestBytes || !utf8.ValidString(saved.Request) ||
			!strings.HasPrefix(saved.Request, "The document:") || !strings.HasSuffix(saved.Request, question) {
			t.Errorf("%d bytes: stored %d bytes ending in %q", size, len(saved.Request), saved.Request[len(saved.Request)-40:])
		}
	}
}

func TestStoredExcerptDoesNotSplitACredentialPastRedaction(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a1B2", 9)
	for shift := 0; shift < len(secret); shift += 5 {
		request := strings.Repeat("x ", (MaxStoredRequestBytes-64)/4-10) + strings.Repeat(" ", shift) + secret + strings.Repeat(" y", MaxStoredRequestBytes)
		run, _ := NewRun("r1", request, DefaultLimits(), time.Now())
		data, err := encodePersistedRun(run, false)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "ghp_") {
			t.Fatalf("shift %d: part of a credential was stored", shift)
		}
	}
}

func TestContractInputAccumulates(t *testing.T) {
	run, err := NewRun("r1", "translate the text", DefaultLimits(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, reply := range []string{"into French", " formal tone ", ""} {
		if err := run.AddContractInput(reply, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if want := "into French\n\nformal tone"; run.ContractInput != want || run.Request != "translate the text" {
		t.Fatalf("input = %q, request = %q", run.ContractInput, run.Request)
	}
	before := run.ContractInput
	if err := run.AddContractInput(strings.Repeat("x", maxContractInputBytes-len(before)-1), time.Now()); err == nil {
		t.Error("input over the combined limit was accepted")
	}
	if run.ContractInput != before {
		t.Error("a refused reply changed the earlier ones")
	}
	if err := run.AddContractInput(strings.Repeat("x", maxContractInputBytes-len(before)-2), time.Now()); err != nil {
		t.Errorf("input at the limit was refused: %v", err)
	}
}
