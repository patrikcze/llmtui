package skill

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// PluginManifestName is the canonical plugin manifest file name.
const PluginManifestName = "plugin.yaml"

// maxManifestBytes caps a plugin manifest; manifests are small by design.
const maxManifestBytes = 16 * 1024

// Manifest is the parsed plugin.yaml. Schema v1 contributes skills only;
// templates and MCP server references are documented future extension points
// and unknown manifest fields are rejected so a v1 build never silently
// ignores a contribution it does not understand.
type Manifest struct {
	SchemaVersion int                `yaml:"schema_version"`
	ID            string             `yaml:"id"`
	Name          string             `yaml:"name"`
	Version       string             `yaml:"version"`
	Description   string             `yaml:"description"`
	Skills        []ManifestSkillRef `yaml:"skills"`
}

// ManifestSkillRef points at one SKILL.md inside the plugin directory.
type ManifestSkillRef struct {
	Path string `yaml:"path"`
}

// Plugin is one discovered plugin: its manifest plus provenance and state.
type Plugin struct {
	Manifest Manifest
	// Root is the canonical absolute plugin directory.
	Root string
	// Source is where the plugin directory was found (user | workspace | extra).
	Source Source
	// Enabled reports whether the user enabled this plugin (config list or
	// /plugins enable), as it is now: see pluginGrant. Disabled plugins stay
	// visible but contribute nothing.
	Enabled bool
	// Digest identifies the plugin's content: its manifest and every file the
	// manifest names. Together with the ID it is what enabling refers to.
	Digest string

	// fromWorkspace marks a plugin that arrives with the workspace: from its
	// own plugin directory, or from an extra path given relative to it.
	fromWorkspace bool

	manifest []byte
	skills   []Skill
	warnings []Warning
	// Err records a manifest validation failure; a broken plugin stays
	// listed so the user can see why it is unusable.
	Err error
}

// ParseManifest parses and validates one plugin.yaml document.
func ParseManifest(raw []byte) (Manifest, error) {
	var m Manifest
	if len(raw) == 0 {
		return m, fmt.Errorf("plugin manifest is empty")
	}
	if len(raw) > maxManifestBytes {
		return m, fmt.Errorf("plugin manifest is %d bytes, over the %d byte limit", len(raw), maxManifestBytes)
	}
	if !utf8.Valid(raw) {
		return m, fmt.Errorf("plugin manifest is not valid UTF-8")
	}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return m, fmt.Errorf("parse plugin manifest: %w", err)
	}
	if m.SchemaVersion != SchemaVersion {
		return m, fmt.Errorf("unsupported schema_version %d (this build understands %d)", m.SchemaVersion, SchemaVersion)
	}
	if err := ValidateID(m.ID); err != nil {
		return m, err
	}
	if strings.TrimSpace(m.Name) == "" {
		return m, fmt.Errorf("plugin %q needs a name", m.ID)
	}
	if strings.TrimSpace(m.Version) == "" {
		return m, fmt.Errorf("plugin %q needs a version", m.ID)
	}
	if strings.TrimSpace(m.Description) == "" {
		return m, fmt.Errorf("plugin %q needs a description", m.ID)
	}
	for _, ref := range m.Skills {
		if strings.TrimSpace(ref.Path) == "" {
			return m, fmt.Errorf("plugin %q declares a skill with an empty path", m.ID)
		}
	}
	return m, nil
}

// resolveInsideRoot resolves rel against root and guarantees the resolved,
// symlink-evaluated path stays inside root. This is the containment check for
// manifest-declared paths: a plugin must never reach outside its own
// directory, whether via "..", an absolute path, or a symlink.
func resolveInsideRoot(root, rel string) (string, error) {
	rel = filepath.Clean(strings.TrimSpace(rel))
	if rel == "" || rel == "." {
		return "", fmt.Errorf("empty path")
	}
	if filepath.IsAbs(rel) || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("path %q escapes the plugin directory", rel)
	}
	rootResolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve plugin root: %w", err)
	}
	abs := filepath.Join(rootResolved, rel)
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if resolved != rootResolved && !strings.HasPrefix(resolved, rootResolved+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q resolves outside the plugin directory", rel)
	}
	return resolved, nil
}

// Pin returns the plugins.enabled entry that enables exactly this content.
func (p Plugin) Pin() string { return p.Manifest.ID + pinSeparator + p.Digest }

// load parses the skills the manifest declares and computes the digest from
// the same bytes, so what is trusted is what is used. Individual bad skills
// become warnings; they never take the whole plugin down.
func (p *Plugin) load(maxBytes int) {
	digest := sha256.New()
	add := func(data []byte) {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(data)))
		digest.Write(length[:])
		digest.Write(data)
	}
	add(p.manifest)
	p.skills, p.warnings = loadPluginSkills(*p, maxBytes, add)
	p.Digest = hex.EncodeToString(digest.Sum(nil))
}

func loadPluginSkills(p Plugin, maxBytes int, digest func([]byte)) (skills []Skill, warns []Warning) {
	for _, ref := range p.Manifest.Skills {
		digest([]byte(ref.Path))
		path, err := resolveInsideRoot(p.Root, ref.Path)
		if err != nil {
			warns = append(warns, Warning{Path: filepath.Join(p.Root, ref.Path), Message: err.Error()})
			continue
		}
		raw, err := readAtMost(path, maxBytes+1) // enough for Parse to refuse it
		if err != nil {
			warns = append(warns, Warning{Path: path, Message: err.Error()})
			continue
		}
		digest(raw)
		s, err := Parse(raw, maxBytes)
		if err != nil {
			warns = append(warns, Warning{Path: path, Message: err.Error()})
			continue
		}
		s.Source = SourcePlugin
		s.Path = path
		s.PluginID = p.Manifest.ID
		skills = append(skills, s)
	}
	return skills, warns
}

func readAtMost(path string, limit int) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, int64(limit)))
}

const pinSeparator = "@sha256:"

// pluginGrant is the user's decision to enable a plugin. It is bound to the
// content that was there when it was made, and to where that was, because an
// ID alone can be claimed by anyone who can add a directory.
//
// A bare ID in plugins.enabled names no content. For a directory the user
// controls it accepts what is found at startup and is bound to that from then
// on. For a plugin that comes with the workspace it is not enough.
type pluginGrant struct {
	digest string
	root   string
	// disabled records /plugins disable, which outlasts a config reload.
	disabled bool
}

func parseGrant(entry string) (id string, grant pluginGrant) {
	id, grant.digest, _ = strings.Cut(strings.TrimSpace(entry), pinSeparator)
	return id, grant
}

// accept decides whether the grant covers p. If not, reason says what the
// user can do.
func (g *pluginGrant) accept(p Plugin) (reason string) {
	switch {
	case g.disabled:
		return fmt.Sprintf("plugin %q was disabled in this session — /plugins enable %s to use it again", p.Manifest.ID, p.Manifest.ID)
	case g.digest == "" && p.fromWorkspace:
		return fmt.Sprintf("plugin %q comes with the workspace, so its ID in plugins.enabled does not enable it — review it with /plugins inspect %s, then /plugins enable %s for this session, or list %q to accept exactly this content",
			p.Manifest.ID, p.Manifest.ID, p.Manifest.ID, p.Pin())
	case g.digest != "" && g.digest != p.Digest:
		return fmt.Sprintf("plugin %q changed since it was enabled and is disabled — review it with /plugins inspect %s, then /plugins enable %s",
			p.Manifest.ID, p.Manifest.ID, p.Manifest.ID)
	case g.root != "" && g.root != p.Root:
		return fmt.Sprintf("plugin %q is now provided by %s instead of %s and is disabled — /plugins enable %s to accept that",
			p.Manifest.ID, p.Root, g.root, p.Manifest.ID)
	}
	g.digest, g.root = p.Digest, p.Root
	return ""
}
