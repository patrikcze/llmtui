package tui

import (
	"context"
	"errors"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/rag"
)

// ragIndexJob is one run of /rag index. It works on its own copy of the
// settings; its messages count only while it is still m.ragJob.
type ragIndexJob struct {
	config rag.BuildConfig
	store  *rag.Store
	cancel context.CancelFunc
	// saving is set once the index is in use and being written to disk.
	saving bool
	// clearAfter removes the file again when /rag clear came during saving.
	clearAfter bool
}

type ragIndexBuiltMsg struct {
	job     *ragIndexJob
	index   *rag.Index
	skipped int
	err     error
}

type ragIndexSavedMsg struct {
	job *ragIndexJob
	err error
}

func (m *Model) startRagIndex() tea.Cmd {
	if m.ragJob != nil {
		return m.fail("rag index: already running — /rag cancel stops it")
	}
	wcfg := m.cfg.RAG.Workspace
	ctx, cancel := context.WithCancel(context.Background())
	job := &ragIndexJob{
		config: rag.BuildConfig{
			Root:       m.ragWorkspaceRoot(),
			Include:    append([]string(nil), wcfg.Include...),
			Exclude:    append([]string(nil), wcfg.Exclude...),
			MaxFileKB:  wcfg.MaxFileKB,
			MaxTotalMB: wcfg.MaxTotalMB,
		},
		store:  m.ragStore,
		cancel: cancel,
	}
	m.ragJob = job
	m.notice = "🔎 indexing " + job.config.Root + " — /rag cancel to stop"
	build := m.ragBuild
	if build == nil {
		build = rag.Build
	}
	return func() tea.Msg {
		defer cancel()
		index, skipped, err := build(ctx, job.config)
		return ragIndexBuiltMsg{job: job, index: index, skipped: skipped, err: err}
	}
}

// stopRagIndex abandons a running build and reports whether there was one.
// The index in use stays as it is.
func (m *Model) stopRagIndex() bool {
	if m.ragJob == nil || m.ragJob.saving {
		return false
	}
	m.ragJob.cancel()
	m.ragJob = nil
	return true
}

// useRagIndex puts a finished build to use and saves it.
func (m *Model) useRagIndex(msg ragIndexBuiltMsg) tea.Cmd {
	job := msg.job
	if job != m.ragJob {
		return nil // cancelled, or the settings changed meanwhile
	}
	if msg.err != nil {
		m.ragJob = nil
		if errors.Is(msg.err, context.Canceled) {
			return nil
		}
		return m.fail("rag index: " + msg.err.Error())
	}
	m.ragIndex = msg.index
	m.ragRoot = job.config.Root
	m.ragBuiltAt = time.Now()
	m.notice = fmt.Sprintf("🔎 indexed %d snippets from %d files (%d skipped) in %s",
		msg.index.Len(), len(msg.index.Sources()), msg.skipped, job.config.Root)
	if !m.ragOn {
		m.notice += " · /rag on to use it"
	}
	if job.store == nil {
		m.ragJob = nil
		return nil
	}
	job.saving = true
	return func() tea.Msg {
		return ragIndexSavedMsg{job: job, err: job.store.Save(msg.index, job.config.Root)}
	}
}

func (m *Model) finishRagIndex(msg ragIndexSavedMsg) tea.Cmd {
	if msg.job == m.ragJob {
		m.ragJob = nil
	}
	if msg.job.clearAfter {
		if err := msg.job.store.Clear(); err != nil {
			return m.fail("rag clear: " + err.Error())
		}
		return nil
	}
	if msg.err != nil {
		return m.fail("rag index saved in memory but not persisted: " + msg.err.Error())
	}
	return nil
}

// clearRagIndex drops the index from memory and disk.
func (m *Model) clearRagIndex() tea.Cmd {
	if !m.stopRagIndex() && m.ragJob != nil {
		m.ragJob.clearAfter = true
	}
	if m.ragStore != nil {
		if err := m.ragStore.Clear(); err != nil {
			return m.fail("rag clear: " + err.Error())
		}
	}
	m.ragIndex = nil
	m.ragLast = nil
	m.ragRoot = ""
	m.ragBuiltAt = time.Time{}
	m.notice = "🔎 RAG index cleared"
	return nil
}
