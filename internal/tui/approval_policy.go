package tui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/patrikcze/llmtui/internal/tools"
)

const scopedApprovalTTL = 15 * time.Minute

type capabilityGrant struct {
	tool        string
	target      string
	pathPattern bool
	// variant fingerprints the part of the call that a target alone does not
	// capture — for write_file, the bytes being written. A grant only
	// matches a call with the identical variant, so approving one write can
	// never silently authorise a later write of different content to the
	// same path.
	variant   string
	expiresAt time.Time
}

// capabilityPolicy holds narrowly-scoped, temporary approvals created by
// the approval menu. It never grants a different tool, path, command, MCP
// server/tool pair, or a call after the grant expires.
type capabilityPolicy struct {
	grants []capabilityGrant
}

func (p *capabilityPolicy) Allows(c tools.Call, now time.Time) bool {
	tool, target, variant := approvalScope(c)
	kept := p.grants[:0]
	allowed := false
	for _, grant := range p.grants {
		if !grant.expiresAt.IsZero() && !now.Before(grant.expiresAt) {
			continue
		}
		kept = append(kept, grant)
		if grant.tool != tool || grant.variant != variant {
			continue
		}
		if grant.pathPattern {
			if matched, _ := filepath.Match(grant.target, target); matched {
				allowed = true
			}
		} else if grant.target == target {
			allowed = true
		}
	}
	p.grants = kept
	return allowed
}

func (p *capabilityPolicy) GrantCall(c tools.Call, now time.Time, ttl time.Duration) string {
	tool, target, variant := approvalScope(c)
	if tool == "" {
		return ""
	}
	expires := time.Time{}
	if ttl > 0 {
		expires = now.Add(ttl)
	}
	p.grants = append(p.grants, capabilityGrant{
		tool: tool, target: target, variant: variant, expiresAt: expires,
	})
	return approvalScopeDescription(c)
}

// GrantPath grants a glob-scoped approval. It deliberately leaves variant
// empty, which means a pattern grant can only ever match tools whose scope
// has no variant — read_file and list_dir. A pattern can never blanket-approve
// write_file, because every write carries a content fingerprint.
func (p *capabilityPolicy) GrantPath(tool, pattern string, now time.Time, ttl time.Duration) {
	expires := time.Time{}
	if ttl > 0 {
		expires = now.Add(ttl)
	}
	p.grants = append(p.grants, capabilityGrant{
		tool: tool, target: filepath.Clean(strings.TrimSpace(pattern)),
		pathPattern: true, expiresAt: expires,
	})
}

func (p *capabilityPolicy) Clear() {
	p.grants = nil
}

func (p *capabilityPolicy) Active(now time.Time) int {
	_ = p.Allows(tools.Call{}, now) // prune expired grants
	return len(p.grants)
}

// approvalScope reduces a call to the (tool, target, variant) triple a grant
// is keyed on. target identifies *what* is acted upon; variant pins any
// remaining input that changes the effect of acting on it.
func approvalScope(c tools.Call) (tool, target, variant string) {
	if c.MCPServer != "" {
		sum := sha256.Sum256([]byte(canonicalJSON(c.MCPArgs)))
		return "mcp:" + c.MCPServer + "/" + c.MCPTool, "", hex.EncodeToString(sum[:])
	}
	switch c.Tool {
	case tools.ToolWriteFile:
		// The path says which file is clobbered; the body says with what.
		// Approving "overwrite README.md with these bytes" must not approve
		// "overwrite README.md with anything at all".
		sum := sha256.Sum256([]byte(c.Body + "\x00" + strings.TrimSpace(c.ExpectedResourceID)))
		return c.Tool, filepath.Clean(strings.TrimSpace(c.Path)), hex.EncodeToString(sum[:])
	case tools.ToolEditFile:
		// Path identifies the file; the exact old→new pairs (every one, in
		// order) and the dry-run flag identify the change. Approving one
		// replacement must never authorise a different old_text or new_text,
		// an extra edit, or a real write after a reviewed dry run.
		sum := sha256.Sum256([]byte(tools.EditIdentity(c) + "\x00" + strings.TrimSpace(c.ExpectedResourceID)))
		return c.Tool, filepath.Clean(strings.TrimSpace(c.Path)), hex.EncodeToString(sum[:])
	case tools.ToolReadFile, tools.ToolListDir:
		return c.Tool, filepath.Clean(strings.TrimSpace(c.Path)), ""
	case tools.ToolCreateDirectory:
		// A fixed variant keeps a path-pattern grant from blanket-approving
		// directory creation; only an exact reviewed path is covered.
		return c.Tool, filepath.Clean(strings.TrimSpace(c.Path)), "mkdir"
	case tools.ToolMoveFile:
		// The source is what is moved; the destination is where. Approving
		// one move must never authorise moving the same source elsewhere.
		return c.Tool, filepath.Clean(strings.TrimSpace(c.Path)), "to:" + filepath.Clean(strings.TrimSpace(c.Destination))
	case tools.ToolReadMultipleFiles:
		// The exact path set is the target: approving one batch that names
		// a secret file never covers a different batch. The fixed variant
		// keeps GrantPath patterns (which carry none) from ever matching
		// the joined path list.
		paths := tools.ReadPaths(c)
		for i := range paths {
			paths[i] = filepath.Clean(paths[i])
		}
		return c.Tool, strings.Join(paths, "\x00"), "paths"
	case tools.ToolRunCommand:
		sum := sha256.Sum256([]byte(strings.TrimSpace(c.Body)))
		return c.Tool, hex.EncodeToString(sum[:]), ""
	case tools.ToolWebFetch:
		return c.Tool, strings.TrimSpace(c.Path), strings.Join([]string{strings.TrimSpace(c.WebCacheMode), strconv.Itoa(c.WebCacheMaxAge), strings.TrimSpace(c.WebRefreshEpoch)}, "\x00")
	case tools.ToolWebSearch:
		return c.Tool, strings.TrimSpace(c.Body), ""
	case tools.ToolWebResearch:
		// The question is the target; the exact queries and page count are
		// the variant, so approving one research request never authorises
		// different searches under the same question.
		return c.Tool, strings.TrimSpace(c.Body), strings.Join(append(tools.WebResearchQueries(c), strconv.Itoa(c.Max)), "\x00")
	case tools.ToolLocalContext:
		return c.Tool, strings.TrimSpace(c.ContextKind), ""
	case tools.ToolSkillLoad:
		return "", "", ""
	case tools.ToolPersonalApps:
		// The default (tool, "", "") would let one "always" grant cover
		// every future personal_apps call, of any operation, forever — the
		// exact blanket grant the plan explicitly rules out for this tool.
		// This scopes a grant to the exact request body instead. In
		// practice it is moot for a mutation: callNeedsApproval forces
		// approval for every change_apply regardless of any grant here, and
		// a plan is consumed after one apply, so there is never a second
		// call this variant could even match.
		sum := sha256.Sum256([]byte(c.Body))
		return c.Tool, "", hex.EncodeToString(sum[:])
	default:
		// Every argument counts, so a tool added later is exact from the
		// start: grep, for one, is as much about its pattern, filter and
		// options as about its path.
		return c.Tool, filepath.Clean(strings.TrimSpace(c.Path)), argumentsDigest(c)
	}
}

// argumentsDigest covers all of a call except what only identifies or
// describes this one request.
func argumentsDigest(c tools.Call) string {
	c.ID, c.Invocation, c.ArgumentNotes, c.RepeatConfirmed = "", "", "", false
	data, err := json.Marshal(c)
	if err != nil {
		data = fmt.Appendf(nil, "%#v", c)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// canonicalJSON gives arguments that mean the same the same text: member order
// and layout do not matter. Input that decoding would change in any other way,
// because it is malformed, repeats a member, or holds broken escapes, stands
// for itself only.
func canonicalJSON(raw string) string {
	opaque := "raw:" + raw
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	value, ok := decodeUnique(decoder)
	if !ok {
		return opaque
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return opaque
	}
	data, err := json.Marshal(value)
	if err != nil || strings.Contains(string(data), "\ufffd") || strings.Contains(string(data), `\ufffd`) {
		return opaque
	}
	return "json:" + string(data)
}

func decodeUnique(decoder *json.Decoder) (any, bool) {
	token, err := decoder.Token()
	if err != nil {
		return nil, false
	}
	switch token {
	case json.Delim('{'):
		object := map[string]any{}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, false
			}
			name, _ := key.(string)
			if _, repeated := object[name]; repeated {
				return nil, false
			}
			value, ok := decodeUnique(decoder)
			if !ok {
				return nil, false
			}
			object[name] = value
		}
		_, err := decoder.Token()
		return object, err == nil
	case json.Delim('['):
		list := []any{}
		for decoder.More() {
			value, ok := decodeUnique(decoder)
			if !ok {
				return nil, false
			}
			list = append(list, value)
		}
		_, err := decoder.Token()
		return list, err == nil
	}
	return token, true
}

func approvalScopeDescription(c tools.Call) string {
	if c.MCPServer != "" {
		return fmt.Sprintf("%s/%s with these exact arguments", c.MCPServer, c.MCPTool)
	}
	switch c.Tool {
	case tools.ToolWriteFile:
		return fmt.Sprintf("%s %s with this exact content", c.Tool, strings.TrimSpace(c.Path))
	case tools.ToolEditFile:
		return fmt.Sprintf("%s %s with this exact replacement", c.Tool, strings.TrimSpace(c.Path))
	case tools.ToolReadFile, tools.ToolListDir, tools.ToolWebFetch:
		return fmt.Sprintf("%s %s", c.Tool, strings.TrimSpace(c.Path))
	case tools.ToolReadMultipleFiles:
		return fmt.Sprintf("%s %s", c.Tool, strings.Join(tools.ReadPaths(c), ", "))
	case tools.ToolCreateDirectory:
		return fmt.Sprintf("%s %s", c.Tool, strings.TrimSpace(c.Path))
	case tools.ToolMoveFile:
		return fmt.Sprintf("%s %s → %s", c.Tool, strings.TrimSpace(c.Path), strings.TrimSpace(c.Destination))
	case tools.ToolRunCommand:
		return "this exact command"
	case tools.ToolWebResearch:
		return "this exact web_research request"
	case tools.ToolPersonalApps:
		return "this exact personal_apps request"
	default:
		if path := strings.TrimSpace(c.Path); path != "" {
			return fmt.Sprintf("this exact %s request on %s", c.Tool, path)
		}
		return fmt.Sprintf("this exact %s request", c.Tool)
	}
}
