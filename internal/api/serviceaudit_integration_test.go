package api_test

// iter-0232 round 6 item 14 (round 5's open defect 3): DELETE …/services/{id} wrote its
// `service.deleted` row with no actor at all — a session user with no user. Over the REAL store, in a
// database of its own (newBoundsDB): the row names the session user who deleted the service, and an
// API token's deletion is the token's (no user, via_token).

import (
	"net/http"
	"testing"

	"github.com/teamlead-com/cerbix/internal/authz"
)

func TestAServiceDeletionNamesWhoDeletedIt(t *testing.T) {
	d := newBoundsDB(t)
	token := authz.Principal{UserID: authz.SyntheticTokenActorPrefix + "tok-r6", ViaToken: true,
		AuditLabel: "token:r6-deployer", IsGlobalAdmin: true}
	for _, tc := range []struct {
		label string
		who   authz.Principal
		want  auditRow
	}{
		{"a session user", d.admin, auditRow{orgID: d.orgID, actor: d.admin.UserID, action: "service.deleted"}},
		{"an API token", token, auditRow{orgID: d.orgID, viaToken: true, action: "service.deleted"}},
	} {
		id := d.createdID("create a service", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/services",
			`{"slug":"`+d.uniq("svc")+`","name":"Deleted"}`))
		_, got := d.audited("delete the service as "+tc.label, tc.who, http.StatusNoContent, http.MethodDelete,
			"/api/v1/projects/"+d.projID+"/services/"+id, "")
		tc.want.target = "service=" + id
		wantAudit(t, "delete the service as "+tc.label, got, tc.want)
	}
}
