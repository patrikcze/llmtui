package runtime

import (
	"strings"
	"testing"
)

// The quick check refuses a runtime without a pinned hash of its primary
// library, so every platform and backend of the real pin must have one.
func TestEmbeddedPinHashesEveryPrimaryLibrary(t *testing.T) {
	pin, err := LoadPin()
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for name, platform := range pin.Platforms {
		goos, _, _ := strings.Cut(name, "-")
		backends := []string{""}
		for backend := range platform.Packs {
			backends = append(backends, backend)
		}
		for _, backend := range backends {
			variant, err := platform.ForBackend(backend)
			if err != nil {
				t.Fatal(err)
			}
			files, err := variant.ManagedFiles()
			if err != nil {
				t.Fatal(err)
			}
			checked++
			if files[primaryLibraryName(goos)] == "" {
				t.Errorf("%s %q has no hash of %s", name, backend, primaryLibraryName(goos))
			}
		}
	}
	if checked == 0 {
		t.Error("nothing was checked")
	}
}
