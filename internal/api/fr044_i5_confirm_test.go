package api_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// TestFR044I5GoldensUnchanged (FR-044 I5, NFR-037): for the fixed name set, every builder's output is
// byte for byte what main at f8486029 (the spec's 76c680c plus documents) produced. The goldens in
// testdata/fr044_i5 were captured from that commit before the first change, by the same renderer
// (fr044_i5_render_test.go); they are never edited.
func TestFR044I5GoldensUnchanged(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "fr044_i5", "subscribe_confirm.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	got := fr044I5RenderConfirm(t)
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if g, ok := got[k]; !ok {
			t.Errorf("%s: no longer rendered", k)
		} else if g != want[k] {
			t.Errorf("%s changed:\n got: %q\nwant: %q", k, g, want[k])
		}
	}
	if len(got) != len(want) {
		t.Errorf("rendered %d outputs, the goldens hold %d", len(got), len(want))
	}
}
