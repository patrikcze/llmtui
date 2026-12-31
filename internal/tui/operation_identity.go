package tui

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"

	"github.com/patrikcze/llmtui/internal/history"
	"github.com/patrikcze/llmtui/internal/tools"
)

// bindInvocations gives every call of the current reply its journal identity.
// Binding the same reply twice yields the same identities, so a reply handled
// twice still runs each of its calls once.
func (m *Model) bindInvocations(calls []tools.Call) {
	if m.invocationEpoch == "" {
		var epoch [8]byte
		_, _ = rand.Read(epoch[:]) // never fails since Go 1.24
		m.invocationEpoch = hex.EncodeToString(epoch[:])
	}
	for i := range calls {
		if calls[i].Invocation == "" {
			calls[i].Invocation = fmt.Sprintf("%s/%d/%d", m.invocationEpoch, m.replySeq, i)
		}
	}
}

// repeatsUnresolvedOperation reports whether running c could repeat a side
// effect whose earlier attempt has no recorded outcome.
func (m *Model) repeatsUnresolvedOperation(c tools.Call) bool {
	return !c.RepeatConfirmed && history.IsDurableSideEffect(c) && m.operationLog.Unresolved(c)
}

func (m *Model) pendingRepeatsUnresolved() bool {
	return slices.ContainsFunc(m.pendingCalls, m.repeatsUnresolvedOperation)
}

// confirmRepeats records, on the calls the user just approved, that the
// approval prompt told them about an earlier unresolved attempt.
func (m *Model) confirmRepeats(plan toolBatchPlan) {
	for i, c := range plan.calls {
		if plan.blocked[i] == "" && m.repeatsUnresolvedOperation(c) {
			plan.calls[i].RepeatConfirmed = true
		}
	}
}
