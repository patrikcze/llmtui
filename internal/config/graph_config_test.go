package config

import (
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func loadYAML(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	v := viper.New()
	setDefaults(v)
	v.SetConfigType("yaml")
	if err := v.ReadConfig(strings.NewReader(yaml)); err != nil {
		t.Fatal(err)
	}
	return Load(v)
}

func TestGraphDefaultsAreOffAndBounded(t *testing.T) {
	cfg, err := loadYAML(t, "")
	if err != nil {
		t.Fatal(err)
	}
	g := cfg.Graph
	if g.Enabled || !g.ReviewPlan || g.MaxNodes != 8 || g.MaxModelRequests <= 0 || g.MaxTokens <= 0 || g.MaxElapsed == "" {
		t.Fatalf("graph defaults = %+v", g)
	}
}

func TestLoadRejectsInvalidGraphLimits(t *testing.T) {
	for want, yaml := range map[string]string{
		"graph.max_nodes":       "graph:\n  max_nodes: 17\n",
		"graph budget":          "graph:\n  max_tokens: -1\n",
		"graph.max_elapsed":     "graph:\n  max_elapsed: soon\n",
		"graph.planner_timeout": "graph:\n  planner_timeout: -5s\n",
	} {
		t.Run(want, func(t *testing.T) {
			if _, err := loadYAML(t, yaml); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want one naming %q", err, want)
			}
		})
	}
}
