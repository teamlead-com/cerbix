package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// iter-0232 round 7, step 11: convert-to-service judges a quorum composite's quorum M against the
// children chosen as the service's reliability inputs. A quorum outside 1..<chosen> is refused with a
// sentence of its own. It used to borrow the multi-region refusal's sentence, so a composite whose
// children all sit in one region was told that its children were in more than one region.
func TestConvertToServiceRefusesAQuorumOutsideTheChosenInputsInItsOwnWords(t *testing.T) {
	d := newBoundsDB(t)
	a, b, c := d.newMonitor(), d.newMonitor(), d.newMonitor()
	composite := d.createdID("create composite", d.do(http.MethodPost, "/api/v1/projects/"+d.projID+"/monitors",
		`{"name":`+js(d.uniq("set"))+`,"type":"composite","config":{"children":`+js(a+","+b+","+c)+`,"mode":"quorum","quorum":"2"}}`))

	rec := d.do(http.MethodPost, "/api/v1/monitors/"+composite+"/convert-to-service", `{"sli":[`+js(a)+`]}`)
	const want = "a quorum composite's quorum must be between 1 and the number of children chosen as reliability inputs: quorum 2 is outside 1..1"
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusBadRequest || body["error"] != want || len(body) != 1 {
		t.Fatalf("convert-to-service with quorum 2 over one chosen child = %d %s, want 400 {\"error\":%q}",
			rec.Code, truncate(rec.Body.String()), want)
	}
	if strings.Contains(body["error"], "region") {
		t.Errorf("the refusal of a quorum composite whose children are all in one region speaks of regions: %q", body["error"])
	}
	if n := d.count(`SELECT count(*) FROM services WHERE project_id = $1`, d.projID); n != 0 {
		t.Errorf("%d services after a refused conversion, want 0", n)
	}

	// Within range the same composite converts.
	if rec := d.do(http.MethodPost, "/api/v1/monitors/"+composite+"/convert-to-service", `{"sli":[`+js(a)+`,`+js(b)+`]}`); rec.Code != http.StatusCreated {
		t.Fatalf("convert-to-service with quorum 2 over two chosen children = %d %s, want 201", rec.Code, truncate(rec.Body.String()))
	}
}
