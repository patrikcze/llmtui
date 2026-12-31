package modelprofile

import "testing"

func TestOverlappingConfiguredProfiles(t *testing.T) {
	general := Profile{Name: "general", Match: []string{"qwen"}, Configured: true}
	coder := Profile{Name: "z-coder", Match: []string{"other", "qwen3-coder"}, Configured: true}
	twin := Profile{Name: "a-twin", Match: []string{"QWEN"}, Configured: true}
	for _, order := range [][]Profile{{general, coder, twin}, {twin, coder, general}, {coder, twin, general}} {
		profiles := append(order, BuiltIn()...)
		for model, want := range map[string]string{
			"qwen3-coder-30b": "z-coder", // the longer pattern
			"qwen3-8b":        "a-twin",  // equal patterns: by name
			"llama3.1":        "llama",   // only a built-in
			"unknown":         "default",
		} {
			if got, _ := Match(profiles, model); got.Name != want {
				t.Errorf("%s: %s, want %s", model, got.Name, want)
			}
		}
	}
	// A configured profile wins over a built-in with a longer pattern.
	if got, _ := Match(append([]Profile{general}, BuiltIn()...), "qwen3.8-27b"); got.Name != "general" {
		t.Errorf("got %s", got.Name)
	}
}
