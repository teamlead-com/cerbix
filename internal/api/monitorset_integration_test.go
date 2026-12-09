package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 round 5, item 5 (D-0297's amendment of func-multi-region-quorum.md), over the REAL store:
// POST /api/v1/projects/{projectID}/monitor-sets creates a multi-region set — N members and the quorum
// composite over them — in ONE request and ONE transaction. A refusal names the member it is about
// (`member`: its index, or "composite") with the single create's sentence, and leaves the database as
// it was (the request-value sweep's fingerprint).

const setsPath = "/api/v1/projects/%s/monitor-sets"

var setRegionsAPI = []string{"eu", "us", "ap"}

func setMember(region string) map[string]any {
	return map[string]any{"name": "web @ " + region, "type": "http", "target": "https://example.com/health", "region": region}
}

func setComposite() map[string]any {
	return map[string]any{"name": "web", "type": "composite"}
}

// setBody is a valid set of three members, quorum 2, with what mod changes.
func setBody(mod func(members []map[string]any, composite map[string]any, body map[string]any)) string {
	members := make([]map[string]any, len(setRegionsAPI))
	for i, r := range setRegionsAPI {
		members[i] = setMember(r)
	}
	composite := setComposite()
	body := map[string]any{"members": members, "composite": composite, "quorum": 2}
	if mod != nil {
		mod(members, composite, body)
	}
	b, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func jsonOf(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// setWorld is linkWorld with the sweep's fingerprint of the whole database.
type setWorld struct {
	*linkWorld
	env *sweepEnv
}

func newSetWorld(t *testing.T) *setWorld {
	w := newLinkWorld(t)
	return &setWorld{linkWorld: w, env: &sweepEnv{boundsDB: w.boundsDB}}
}

func (w *setWorld) postSet(p authz.Principal, body string) (int, map[string]any, string) {
	w.t.Helper()
	rec := do(w.h, p, http.MethodPost, fmt.Sprintf(setsPath, w.projID), body)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

func TestCreateMonitorSetCreatesTheWholeSet(t *testing.T) {
	w := newSetWorld(t)
	before := w.footprint("web")
	creates := before.creates
	code, out, raw := w.postSet(w.admin, setBody(func(_ []map[string]any, c map[string]any, _ map[string]any) {
		c["notification_channel_ids"] = []string{w.ch1, w.ch2}
		c["depends_on"] = []string{w.parent}
	}))
	if code != http.StatusCreated {
		t.Fatalf("create the set = %d %s, want 201", code, raw)
	}
	comp, _ := out["composite"].(map[string]any)
	members, _ := out["members"].([]any)
	if comp == nil || len(members) != len(setRegionsAPI) || len(out) != 2 {
		t.Fatalf("the answer = %s, want {composite, members} with %d members", raw, len(setRegionsAPI))
	}
	ids := make([]string, len(members))
	for i, m := range members {
		mm, _ := m.(map[string]any)
		if mm["region"] != setRegionsAPI[i] || mm["name"] != "web @ "+setRegionsAPI[i] {
			t.Fatalf("member %d = %v, want the request's order", i, mm)
		}
		ids[i], _ = mm["id"].(string)
		if _, ok := mm["management"]; ok {
			t.Fatalf("member %d carries a management block: the answer is the monitor as POST …/monitors answers it", i)
		}
	}
	cfg, _ := comp["config"].(map[string]any)
	if cfg["children"] != strings.Join(ids, ",") || cfg["mode"] != "quorum" || cfg["quorum"] != "2" {
		t.Fatalf("the composite's config = %v, want children %s in order, mode quorum, quorum 2", cfg, strings.Join(ids, ","))
	}
	if comp["type"] != "composite" || comp["region"] != "core" {
		t.Fatalf("the composite = %v", comp)
	}
	// The stored composite is what the answer says.
	stored := w.created("read the composite", w.do(http.MethodGet, "/api/v1/monitors/"+comp["id"].(string), ""))
	if sc, _ := stored["config"].(map[string]any); sc["children"] != cfg["children"] {
		t.Fatalf("the stored children = %v, want %v", sc["children"], cfg["children"])
	}
	after := w.footprint("web")
	if after.monitors != 1 || after.edges != 1 || after.links != 2 {
		t.Fatalf("the composite's footprint = %+v, want one monitor, one edge, two links", after)
	}
	if n := w.count(`SELECT count(*) FROM monitors WHERE project_id = $1 AND name LIKE 'web @ %'`, w.projID); n != len(setRegionsAPI) {
		t.Fatalf("%d members stored, want %d", n, len(setRegionsAPI))
	}
	if after.creates != creates+len(setRegionsAPI)+1 || after.deletes != before.deletes {
		t.Fatalf("monitor.create records %d → %d, monitor.delete %d → %d: want one create per monitor and no delete",
			creates, after.creates, before.deletes, after.deletes)
	}
}

// A refusal of the first, a middle or the last member, or of the composite: 400 with the single
// create's sentence and the index (or "composite"), and the database exactly as before.
func TestCreateMonitorSetRefusalNamesTheMemberAndLeavesNothing(t *testing.T) {
	w := newSetWorld(t)
	faults := []struct {
		name string
		// apply breaks one monitor-create body.
		apply     func(b map[string]any, composite bool)
		wantError string // "" when only the single create's sentence is compared
	}{
		{"validation", func(b map[string]any, composite bool) {
			if composite {
				b["recovery_threshold"] = 2
			} else {
				b["target"] = ""
			}
		}, ""},
		{"a foreign channel", func(b map[string]any, _ bool) { b["notification_channel_ids"] = []string{w.ch1, w.foreignCh} },
			"routing reference is not in this project"},
		{"a foreign parent", func(b map[string]any, _ bool) { b["depends_on"] = []string{w.foreignMonitor} },
			"dependencies must be other monitors of the same project"},
		{"a malformed id", func(b map[string]any, _ bool) { b["escalation_policy_id"] = "not-a-uuid" }, malformedIDSentenceWant},
		{"a NUL", func(b map[string]any, _ bool) { b["name"] = "web\x00x" }, nulSentenceWant},
	}
	for _, at := range []any{0, 1, 2, "composite"} {
		for _, f := range faults {
			t.Run(fmt.Sprintf("%s at %v", f.name, at), func(t *testing.T) {
				// The single create's answer to the same broken body. The composite's reference names a
				// child, since the single create refuses a composite with none before anything else.
				var ref map[string]any
				if at == "composite" {
					ref = setComposite()
					f.apply(ref, true)
					ref["config"] = map[string]string{"children": w.parent, "mode": "quorum", "quorum": "1"}
				} else {
					ref = setMember(setRegionsAPI[at.(int)])
					f.apply(ref, false)
				}
				single := w.do(http.MethodPost, "/api/v1/projects/"+w.projID+"/monitors", jsonOf(ref))
				var singleOut map[string]any
				_ = json.Unmarshal(single.Body.Bytes(), &singleOut)
				if single.Code != http.StatusBadRequest || singleOut["error"] == nil {
					t.Fatalf("the single create of the broken body = %d %s, want a 400", single.Code, single.Body.String())
				}
				if f.wantError != "" && singleOut["error"] != f.wantError {
					t.Fatalf("the single create said %v, want %q", singleOut["error"], f.wantError)
				}
				fp := w.env.fingerprint()
				code, out, raw := w.postSet(w.admin, setBody(func(members []map[string]any, c map[string]any, _ map[string]any) {
					if at == "composite" {
						f.apply(c, true)
					} else {
						f.apply(members[at.(int)], false)
					}
				}))
				wantMember := any("composite")
				if i, ok := at.(int); ok {
					wantMember = float64(i)
				}
				if code != http.StatusBadRequest || out["error"] != singleOut["error"] || out["member"] != wantMember || len(out) != 2 {
					t.Fatalf("create the set = %d %s, want 400 {\"error\":%q,\"member\":%v}", code, raw, singleOut["error"], at)
				}
				if got := w.env.fingerprint(); got != fp {
					t.Fatalf("a refused set changed the database:\nbefore %s\nafter  %s", fp, got)
				}
			})
		}
	}
}

// The body's own faults: 400 with no `member`, nothing written.
func TestCreateMonitorSetBodyFaults(t *testing.T) {
	w := newSetWorld(t)
	many := func(n int) func([]map[string]any, map[string]any, map[string]any) {
		return func(_ []map[string]any, _ map[string]any, b map[string]any) {
			ms := make([]map[string]any, n)
			for i := range ms {
				ms[i] = setMember(fmt.Sprintf("r%d", i))
			}
			b["members"] = ms
		}
	}
	for _, tc := range []struct {
		name   string
		mod    func([]map[string]any, map[string]any, map[string]any)
		want   string
		member any // nil: no member
	}{
		{"one member", many(1), "a set has between 2 and 32 members", nil},
		{"no member", many(0), "a set has between 2 and 32 members", nil},
		{"33 members", many(33), "a set has between 2 and 32 members", nil},
		{"a repeated region", func(m []map[string]any, _ map[string]any, _ map[string]any) { m[2]["region"] = " EU" },
			"two members of a set have the same region", nil},
		{"quorum 0", func(_ []map[string]any, _ map[string]any, b map[string]any) { b["quorum"] = 0 },
			"quorum must be between 1 and the number of members", nil},
		{"quorum above the members", func(_ []map[string]any, _ map[string]any, b map[string]any) { b["quorum"] = 4 },
			"quorum must be between 1 and the number of members", nil},
		{"no quorum", func(_ []map[string]any, _ map[string]any, b map[string]any) { delete(b, "quorum") },
			"quorum must be between 1 and the number of members", nil},
		{"config.children", func(_ []map[string]any, c map[string]any, _ map[string]any) {
			c["config"] = map[string]string{"children": w.parent}
		}, "the composite's config.children, config.mode and config.quorum are set by the server", nil},
		{"config.mode", func(_ []map[string]any, c map[string]any, _ map[string]any) {
			c["config"] = map[string]string{"mode": "all"}
		}, "the composite's config.children, config.mode and config.quorum are set by the server", nil},
		{"config.quorum, empty", func(_ []map[string]any, c map[string]any, _ map[string]any) {
			c["config"] = map[string]string{"quorum": ""}
		}, "the composite's config.children, config.mode and config.quorum are set by the server", nil},
		{"an unknown field", func(_ []map[string]any, _ map[string]any, b map[string]any) { b["extra"] = true }, "invalid JSON body", nil},
		{"a member of type composite", func(m []map[string]any, _ map[string]any, _ map[string]any) {
			m[1] = map[string]any{"name": "web @ us", "type": "composite", "region": "us"}
		}, "a member of a set cannot be a composite", float64(1)},
		{"a member's unknown field", func(m []map[string]any, _ map[string]any, _ map[string]any) { m[2]["extra"] = true },
			"invalid JSON body", float64(2)},
		{"a composite of another type", func(_ []map[string]any, c map[string]any, _ map[string]any) { c["type"] = "http" },
			"the set's composite must be of type composite", "composite"},
		{"no composite", func(_ []map[string]any, _ map[string]any, b map[string]any) { delete(b, "composite") },
			"the set's composite must be of type composite", "composite"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fp := w.env.fingerprint()
			code, out, raw := w.postSet(w.admin, setBody(tc.mod))
			wantKeys := 1
			if tc.member != nil {
				wantKeys = 2
			}
			if code != http.StatusBadRequest || out["error"] != tc.want || out["member"] != tc.member || len(out) != wantKeys {
				t.Fatalf("create the set = %d %s, want 400 {\"error\":%q} with member %v", code, raw, tc.want, tc.member)
			}
			if got := w.env.fingerprint(); got != fp {
				t.Fatalf("a refused set changed the database:\nbefore %s\nafter  %s", fp, got)
			}
		})
	}
}

// An outsider and a reader get the single create's answers, and nothing is written.
func TestCreateMonitorSetAnswersAsTheSingleCreateToWhoMayNotWrite(t *testing.T) {
	w := newSetWorld(t)
	outsiderUser, err := w.st.CreateLocalUser(w.ctx, "outsider@example.com", "Outsider", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	readerUser, err := w.st.CreateLocalUser(w.ctx, "reader@example.com", "Reader", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	m := domain.Membership{OrgID: w.orgID, UserID: readerUser.ID, Role: domain.RoleViewer}
	if _, err := w.st.CreateMembership(w.ctx, m, fixtureAuditActor); err != nil {
		t.Fatal(err)
	}
	for _, who := range []struct {
		name string
		p    authz.Principal
		want int
	}{
		{"an outsider", authz.Principal{UserID: outsiderUser.ID}, http.StatusNotFound},
		{"a reader", authz.Principal{UserID: readerUser.ID, Memberships: []domain.Membership{m}}, http.StatusForbidden},
	} {
		t.Run(who.name, func(t *testing.T) {
			single := do(w.h, who.p, http.MethodPost, "/api/v1/projects/"+w.projID+"/monitors", jsonOf(setMember("eu")))
			fp := w.env.fingerprint()
			code, _, raw := w.postSet(who.p, setBody(nil))
			if single.Code != who.want || code != single.Code || strings.TrimSpace(raw) != strings.TrimSpace(single.Body.String()) {
				t.Fatalf("the set = %d %s, the single create = %d %s; want both %d and the same body", code, raw,
					single.Code, single.Body.String(), who.want)
			}
			if got := w.env.fingerprint(); got != fp {
				t.Fatalf("a refused set changed the database")
			}
		})
	}
}
