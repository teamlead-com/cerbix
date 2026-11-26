package domain

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/teamlead-com/cerbix/internal/alerttext"
)

// FR-044 I10, the server's half of "the SPA's limits equal the server's": the three constants the
// forms count against (frontend/src/lib/textBounds.ts) are read from their source lines and compared
// with alerttext's. A form that allowed more than a door would submit a value the server refuses; one
// that allowed less would block a value the server accepts.
func TestFR044SPALimitsEqualTheServers(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "frontend", "src", "lib", "textBounds.ts"))
	if err != nil {
		t.Fatalf("read the SPA's limits: %v", err)
	}
	for name, want := range map[string]int{
		"NAME_MAX":  alerttext.NameMax,
		"TITLE_MAX": alerttext.TitleMax,
		"BODY_MAX":  alerttext.BodyMax,
	} {
		re := regexp.MustCompile(`(?m)^export const ` + name + ` = ([0-9_]+)\s*;?\s*$`)
		all := re.FindAllSubmatch(src, -1)
		if len(all) != 1 {
			t.Errorf("%s: %d declarations of the form `export const %s = <number>`, want exactly one", name, len(all), name)
			continue
		}
		got, err := strconv.Atoi(string(regexp.MustCompile(`_`).ReplaceAll(all[0][1], nil)))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got != want {
			t.Errorf("the SPA's %s = %d, the server's = %d", name, got, want)
		}
	}
}
