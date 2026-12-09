package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestAvailabilityEndpoints(t *testing.T) {
	h := newHandler(seededStore())

	// Monitor availability (viewer can read).
	rec := do(h, p1Viewer, http.MethodGet, "/api/v1/monitors/mon1/availability?days=90", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("monitor availability = %d, want 200", rec.Code)
	}
	var days []struct {
		Up            int64   `json:"up"`
		Total         int64   `json:"total"`
		UptimePercent float64 `json:"uptime_percent"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &days)
	if len(days) != 2 || days[1].UptimePercent != 100 {
		t.Fatalf("monitor availability body = %+v", days)
	}

	// Project availability.
	if rec := do(h, p1Viewer, http.MethodGet, "/api/v1/projects/p1/availability", ""); rec.Code != http.StatusOK {
		t.Fatalf("project availability = %d, want 200", rec.Code)
	}

	// Isolation: another org's project hidden.
	if rec := do(h, p1Viewer, http.MethodGet, "/api/v1/projects/p3/availability", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-project availability = %d, want 404", rec.Code)
	}
}

// No days is an empty list, `[]`, as openapi.yaml describes the answer — not `null`, which the store's
// nil slice encoded to. The SPA's Dashboard took a new project's `200 null` for a refused read and
// showed an error instead of the onboarding guide (iter-0232 round 2, caught by the E2E onboarding test).
func TestAvailabilityWithNoDaysIsAnEmptyList(t *testing.T) {
	fs := seededStore()
	fs.noAvailability = true
	h := newHandler(fs)
	for _, path := range []string{"/api/v1/monitors/mon1/availability?days=90", "/api/v1/projects/p1/availability"} {
		rec := do(h, p1Viewer, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d, want 200", path, rec.Code)
		}
		if got := strings.TrimSpace(rec.Body.String()); got != "[]" {
			t.Fatalf("%s body = %s, want []", path, got)
		}
	}
}
