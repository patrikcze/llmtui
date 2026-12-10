package tui

// Staleness of task graph results. A node's result rests on the files its
// tools read in full; tools report each such read as a complete FileVersion
// (path and SHA-256). Before the next node starts, the files behind every
// result that an unfinished node still consumes are hashed again, off the
// Update goroutine and only through the workspace boundary (os.Root). A
// changed, missing or redirected file invalidates the producer through
// taskgraph.Run.Invalidate: a read node reruns if attempts remain, otherwise
// it fails and blocks its consumers; a write node is never replayed and needs
// reconciliation.
//
// A write by a node that depends on the reader is part of the plan and
// updates the version the reader is expected to have seen; a write by any
// other node, or a change from outside the graph, does not.
//
// What this does not see: a change during a node (checked at node boundaries
// only), reads that are partial, directory listings, grep, read_multiple_files
// and run_command output. Those leave no complete file version.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/patrikcze/llmtui/internal/taskgraph"
	"github.com/patrikcze/llmtui/internal/tools"
)

// maxGraphHashBytes bounds one file re-hash; a larger file counts as changed.
const maxGraphHashBytes = 256 << 20

type graphFileVersion struct{ path, digest string }

type graphFreshnessMsg struct {
	gen   int
	stale map[string]string // node ID -> reason
}

// noteGraphReads keeps the complete file versions the active node's tools saw.
func (m *Model) noteGraphReads(results []tools.Result) {
	node, ok := m.graphNode()
	if !ok {
		return
	}
	m.noteRequiredReads(node, results)
	for _, r := range results {
		v := r.Meta.FileVersion
		if r.Err != nil || v == nil || !v.Complete || v.Digest == "" || v.Path == "" {
			continue
		}
		reads := slices.DeleteFunc(m.graph.reads[node.ID], func(f graphFileVersion) bool { return f.path == v.Path })
		m.graph.reads[node.ID] = append(reads, graphFileVersion{path: v.Path, digest: v.Digest})
		if !tools.IsReadOnlyBuiltin(r.Call.Tool) {
			// This node's write is part of the plan: the nodes it depends on
			// now expect the new version. A change by anything else, a sibling
			// included, still counts as stale.
			for _, id := range graphAncestors(m.graph.run.Graph(), node.ID) {
				for i, f := range m.graph.reads[id] {
					if f.path == v.Path {
						m.graph.reads[id][i].digest = v.Digest
					}
				}
			}
		}
	}
}

// graphAncestors lists every node id depends on, directly or not.
func graphAncestors(g *taskgraph.Graph, id string) []string {
	seen := map[string]bool{}
	var walk func(string)
	walk = func(n string) {
		node, _ := g.Node(n)
		for _, dep := range node.DependsOn {
			if !seen[dep] {
				seen[dep] = true
				walk(dep)
			}
		}
	}
	walk(id)
	return slices.Sorted(maps.Keys(seen))
}

// graphResultNeeded reports whether a node that can still run takes one of
// id's outputs as input.
func graphResultNeeded(run *taskgraph.Run, id string) bool {
	node, _ := run.Graph().Node(id)
	return slices.ContainsFunc(node.Outputs, func(out taskgraph.Output) bool { return run.StillNeeded(id + "/" + out.Name) })
}

// checkGraphFreshness starts re-hashing the files behind results that are
// still needed, or returns nil when there is nothing to check.
func (m *Model) checkGraphFreshness() tea.Cmd {
	g := m.graph
	files := map[string][]graphFileVersion{}
	for _, id := range g.run.Graph().Order() {
		if g.run.Status(id).State == taskgraph.StateSucceeded && len(g.reads[id]) > 0 && graphResultNeeded(g.run, id) {
			files[id] = slices.Clone(g.reads[id])
		}
	}
	if len(files) == 0 {
		return nil
	}
	// No gen bump: a checkpoint result still in flight must not be dropped.
	// cancelGraph bumps gen, which discards this check's result.
	g.phase, g.since = graphChecking, time.Now()
	gen, root := g.gen, m.graphWorkspace()
	return func() tea.Msg {
		stale := map[string]string{}
		ws, err := os.OpenRoot(root)
		if err != nil {
			for id := range files {
				stale[id] = "the workspace could not be opened to check node " + id + "'s files"
			}
			return graphFreshnessMsg{gen: gen, stale: stale}
		}
		defer func() { _ = ws.Close() }()
		for id, versions := range files {
			for _, v := range versions {
				if digest, err := hashWorkspaceFile(ws, v.path); err != nil || digest != v.digest {
					stale[id] = fmt.Sprintf("%s changed after node %s read it", v.path, id)
					break
				}
			}
		}
		return graphFreshnessMsg{gen: gen, stale: stale}
	}
}

// hashWorkspaceFile hashes a regular file without leaving the workspace: a
// symlink to somewhere outside makes os.Root refuse the open.
func hashWorkspaceFile(root *os.Root, rel string) (string, error) {
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxGraphHashBytes+1))
	if err != nil {
		return "", err
	}
	if n > maxGraphHashBytes {
		return "", errors.New("file too large to check")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (m *Model) handleGraphFreshness(msg graphFreshnessMsg) (tea.Model, tea.Cmd) {
	g := m.graph
	if g == nil || msg.gen != g.gen || g.phase != graphChecking {
		return m, nil
	}
	if len(msg.stale) > 0 {
		invalidated, err := g.run.RevalidateFreshness(time.Now(), func(a taskgraph.Artifact) (bool, string) {
			id, _, _ := strings.Cut(strings.TrimPrefix(a.Ref, "memory:"), "/")
			reason, stale := msg.stale[id]
			return !stale, reason
		})
		if err != nil {
			return m, m.cancelGraph("freshness check: " + err.Error())
		}
		for _, id := range invalidated {
			delete(g.reads, id)
			for ref := range g.bodies {
				if strings.HasPrefix(ref, id+"/") {
					delete(g.bodies, ref)
				}
			}
		}
		m.notice = "task graph · stale result: " + strings.Join(invalidated, ", ")
	}
	return m, m.startReadyGraphNode()
}
