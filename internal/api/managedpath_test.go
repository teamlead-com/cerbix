package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/teamlead-com/cerbix/internal/store"
)

// serviceDeclaresStore refuses every monitor deletion as a file-owned service declaring the monitor.
type serviceDeclaresStore struct {
	*fakeStore
	refusal *store.ServiceDeclaresMonitorError
}

func (s serviceDeclaresStore) DeleteMonitorByPrincipal(context.Context, string, store.AuditActor) error {
	return s.refusal
}

// iter-0232 round 4, item 21: a 409 managed_by_file names the bundle path only when there is one. A
// monitor or a service a file provider owns with no source path answers a `management` block without
// a "path" key, as the monitor's own `management` read block omits it, instead of "path": "".
func TestManagedByFileOmitsAnEmptyPath(t *testing.T) {
	management := func(t *testing.T, label string, code int, raw []byte) map[string]any {
		t.Helper()
		var body struct {
			Error      string         `json:"error"`
			Management map[string]any `json:"management"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || code != http.StatusConflict || body.Error != "managed_by_file" || body.Management == nil {
			t.Fatalf("%s = %d %s, want 409 managed_by_file with a management block", label, code, raw)
		}
		return body.Management
	}

	t.Run("the monitor's own provenance", func(t *testing.T) {
		for _, tc := range []struct {
			path     string
			wantPath bool
		}{{"", false}, {"acme-payments.yaml", true}} {
			fs := seededStore()
			fs.managed = map[string]store.FileManagement{"mon1": {Provider: "platform", UID: "api", SourcePath: tc.path}}
			h := newHandler(fs)
			for _, req := range []struct{ method, body string }{{http.MethodPatch, `{"name":"x"}`}, {http.MethodDelete, ""}} {
				rec := do(h, o1Admin, req.method, "/api/v1/monitors/mon1", req.body)
				mg := management(t, req.method, rec.Code, rec.Body.Bytes())
				got, has := mg["path"]
				if has != tc.wantPath || (has && got != tc.path) {
					t.Fatalf("%s with source path %q: management = %v, want path present=%v", req.method, tc.path, mg, tc.wantPath)
				}
				if mg["provider"] != "platform" || mg["uid"] != "api" || mg["read_only"] != true || mg["source"] != "file" {
					t.Fatalf("%s: management = %v", req.method, mg)
				}
			}
		}
	})

	t.Run("a service's provenance", func(t *testing.T) {
		for _, tc := range []struct {
			path     string
			wantPath bool
		}{{"", false}, {"acme-services.yaml", true}} {
			h := quietHandler(serviceDeclaresStore{fakeStore: seededStore(), refusal: &store.ServiceDeclaresMonitorError{
				ServiceID: "svc1", Service: store.FileManagement{Provider: "platform", UID: "checkout", SourcePath: tc.path}}}).Router()
			rec := do(h, o1Admin, http.MethodDelete, "/api/v1/monitors/mon1", "")
			mg := management(t, "DELETE", rec.Code, rec.Body.Bytes())
			got, has := mg["path"]
			if has != tc.wantPath || (has && got != tc.path) {
				t.Fatalf("DELETE with the service's source path %q: management = %v, want path present=%v", tc.path, mg, tc.wantPath)
			}
			if mg["provider"] != "platform" || mg["uid"] != "checkout" || mg["via"] != "service" || mg["read_only"] != true {
				t.Fatalf("DELETE: management = %v", mg)
			}
		}
	})
}
