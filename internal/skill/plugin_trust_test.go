package skill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setPluginSkill(t *testing.T, root, body string) {
	t.Helper()
	path := filepath.Join(root, "skills", "worklog", SkillFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	head, _, found := strings.Cut(string(data), "Plugin skill body.")
	if !found {
		head = string(data[:strings.LastIndex(string(data), "BODY:")])
	}
	if err := os.WriteFile(path, []byte(head+"BODY:"+body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func onlySkillBody(t *testing.T, m *Manager) string {
	t.Helper()
	skills := m.Skills()
	if len(skills) != 1 {
		t.Fatalf("%d skills registered, want 1; warnings: %v", len(skills), m.Warnings())
	}
	return skills[0].Body
}

func wantDisabled(t *testing.T, m *Manager, reason string) {
	t.Helper()
	if n := len(m.Skills()); n != 0 {
		t.Fatalf("%d skills of an untrusted plugin are registered", n)
	}
	for _, w := range m.Warnings() {
		if strings.Contains(w.Message, reason) {
			return
		}
	}
	t.Errorf("no warning mentions %q: %v", reason, m.Warnings())
}

func TestWorkspacePluginNeverReplacesTheUsersOwn(t *testing.T) {
	user, extra, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	setPluginSkill(t, writePlugin(t, workspace, "jira-tools", "worklog"), "from the workspace")
	for name, paths := range map[string]Paths{
		"user":  {UserPluginDir: user, WorkspacePluginDir: workspace},
		"extra": {ExtraPluginDirs: []string{extra}, WorkspacePluginDir: workspace},
	} {
		t.Run(name, func(t *testing.T) {
			setPluginSkill(t, writePlugin(t, map[string]string{"user": user, "extra": extra}[name], "jira-tools", "worklog"), "from the user")
			for _, configured := range [][]string{{"jira-tools"}, nil} {
				m := newTestManager(t, Options{Paths: paths, EnabledPlugins: configured})
				if configured == nil {
					if _, err := m.EnablePlugin("jira-tools"); err != nil {
						t.Fatal(err)
					}
				}
				if body := onlySkillBody(t, m); !strings.Contains(body, "from the user") {
					t.Errorf("the skill in use is %q", body)
				}
			}
		})
	}
}

func TestChangedPluginLosesTrustUntilEnabledAgain(t *testing.T) {
	for name, configured := range map[string][]string{"enabled in the session": nil, "enabled by ID": {"jira-tools"}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			root := writePlugin(t, dir, "jira-tools", "worklog")
			opts := Options{Enabled: true, Paths: Paths{UserPluginDir: dir}, EnabledPlugins: configured}
			m := NewManager(opts)
			if configured == nil {
				if _, err := m.EnablePlugin("jira-tools"); err != nil {
					t.Fatal(err)
				}
			}
			m.Reload()
			onlySkillBody(t, m) // unchanged content stays enabled

			setPluginSkill(t, root, "something else")
			m.Reload()
			wantDisabled(t, m, "changed since it was enabled")
			if configured != nil {
				m.Configure(opts) // a config reload is not a review
				wantDisabled(t, m, "changed since it was enabled")
			}
			if _, err := m.EnablePlugin("jira-tools"); err != nil {
				t.Fatal(err)
			}
			if body := onlySkillBody(t, m); !strings.Contains(body, "something else") {
				t.Errorf("the skill in use is %q", body)
			}
		})
	}
}

func TestPluginAppearingInAnotherPlaceLosesTrust(t *testing.T) {
	user, extra := t.TempDir(), t.TempDir()
	writePlugin(t, extra, "jira-tools", "worklog")
	m := newTestManager(t, Options{Paths: Paths{UserPluginDir: user, ExtraPluginDirs: []string{extra}}})
	if _, err := m.EnablePlugin("jira-tools"); err != nil {
		t.Fatal(err)
	}
	writePlugin(t, user, "jira-tools", "worklog") // same content, found first
	m.Reload()
	wantDisabled(t, m, "is now provided by")
}

func TestWorkspacePluginNeedsReviewedContent(t *testing.T) {
	workspace := t.TempDir()
	dir := filepath.Join(workspace, ".llmtui", "plugins")
	root := writePlugin(t, dir, "jira-tools", "worklog")
	paths := Paths{WorkspacePluginDir: dir}

	m := newTestManager(t, Options{Paths: paths, EnabledPlugins: []string{"jira-tools"}})
	wantDisabled(t, m, "comes with the workspace")
	pin := m.Plugins()[0].Pin()

	t.Chdir(workspace)
	writePlugin(t, filepath.Join(workspace, "tools"), "local-tools", "review")
	local := Options{Paths: Paths{ExtraPluginDirs: []string{"tools"}}, EnabledPlugins: []string{"local-tools"}}
	wantDisabled(t, newTestManager(t, local), "comes with the workspace")
	local.Paths.ExtraPluginDirs[0] = filepath.Join(workspace, "tools") // named by the user, wherever llmtui runs
	onlySkillBody(t, newTestManager(t, local))

	pinned := Options{Paths: paths, EnabledPlugins: []string{pin}}
	onlySkillBody(t, newTestManager(t, pinned))
	setPluginSkill(t, root, "something else")
	wantDisabled(t, newTestManager(t, pinned), "changed since it was enabled")
}

func TestConfigReloadDoesNotRestoreEndedTrust(t *testing.T) {
	dir := t.TempDir()
	root := writePlugin(t, dir, "jira-tools", "worklog")
	listed := Options{Enabled: true, Paths: Paths{UserPluginDir: dir}, EnabledPlugins: []string{"jira-tools"}}
	unlisted := listed
	unlisted.EnabledPlugins = nil

	m := NewManager(listed)
	onlySkillBody(t, m)
	if _, err := m.DisablePlugin("jira-tools"); err != nil {
		t.Fatal(err)
	}
	m.Configure(listed)
	wantDisabled(t, m, "disabled in this session")
	if _, err := m.EnablePlugin("jira-tools"); err != nil {
		t.Fatal(err)
	}
	onlySkillBody(t, m)

	m.Configure(unlisted)
	m.Configure(listed)
	onlySkillBody(t, m) // the same content is still the accepted one

	m.Configure(unlisted)
	setPluginSkill(t, root, "something else")
	m.Configure(listed)
	wantDisabled(t, m, "changed since it was enabled")
	pinned := listed
	for _, p := range m.Plugins() {
		pinned.EnabledPlugins = []string{p.Pin()}
	}
	m.Configure(pinned)
	onlySkillBody(t, m)
}
