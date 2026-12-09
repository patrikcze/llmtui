package config

import (
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func TestLoadRejectsInvalidContextCapacityOverrides(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "negative_context_max_tokens",
			yaml: "context:\n  max_context_tokens: -10\n",
			want: "context.max_context_tokens",
		},
		{
			name: "negative_reserve_response_tokens",
			yaml: "context:\n  reserve_response_tokens: -1\n",
			want: "context.reserve_response_tokens",
		},
		{
			name: "zero_provider_capability_context_window",
			yaml: "providers:\n  lmstudio:\n    type: openai\n    base_url: http://localhost:1234/v1\n    capabilities:\n      context_window_tokens: 0\n",
			want: "context_window_tokens",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := viper.New()
			v.SetConfigType("yaml")
			if err := v.ReadConfig(strings.NewReader(tc.yaml)); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(v); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load() err = %v, want error containing %q", err, tc.want)
			}
		})
	}
}
