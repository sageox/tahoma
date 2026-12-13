package tahoma

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// groupCall sends a dashboard request about groups and returns its status and error
// message, the message "" when it succeeded.
func (r *rig) groupCall(path, body string) (int, string) {
	code, _, msg := r.groupCallID(path, body)
	return code, msg
}

// groupCallID is groupCall that also returns the ID in the answer, a new group's.
func (r *rig) groupCallID(path, body string) (int, int64, string) {
	r.t.Helper()
	resp, err := r.ui("POST", path, body)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		ID    int64
		Error string
	}
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out.ID, out.Error
}

// sidebarGroups is what the dashboard's sidebar reads: the groups, and the group each
// coworker is in (0 for none).
func (r *rig) sidebarGroups() ([]Group, map[string]int64) {
	r.t.Helper()
	resp, err := r.ui("GET", "/api/overview", "")
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var ov struct {
		Groups    []Group
		Coworkers []struct {
			ID    string
			Group int64
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&ov); err != nil {
		r.t.Fatal(err)
	}
	in := map[string]int64{}
	for _, c := range ov.Coworkers {
		in[c.ID] = c.Group
	}
	return ov.Groups, in
}

// A person makes a group on the dashboard and drags coworkers into it and out again. A
// group's name is unique whatever its case; renaming a group keeps its coworkers, and
// deleting it leaves them in no group. Each change is in the audit log.
func TestCoworkerGroups(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", script(result("ok")))
	r.coworker("Wren", script(result("ok")))
	beforeFinch, _ := r.srv.S.Coworker("finch")
	beforeWren, _ := r.srv.S.Coworker("wren")

	code, id, msg := r.groupCallID("/api/groups", `{"Name":"  Reviewers "}`)
	if code != 200 || id == 0 {
		t.Fatalf("create: %d %d %s", code, id, msg)
	}
	for body, want := range map[string]string{
		`{"Name":"reviewers"}`:                       `a group named "reviewers" already exists`,
		`{"Name":"   "}`:                             "name the group",
		`{"Name":"` + strings.Repeat("x", 41) + `"}`: "a group's name is at most 40 characters",
	} {
		if code, msg := r.groupCall("/api/groups", body); code != 400 || msg != want {
			t.Fatalf("create %s: %d %q, want 400 %q", body, code, msg, want)
		}
	}

	if code, msg := r.groupCall("/api/coworkers/finch/group", fmt.Sprintf(`{"Group":%d}`, id)); code != 200 {
		t.Fatalf("move finch in: %d %s", code, msg)
	}
	groups, in := r.sidebarGroups()
	if !slices.Equal(groups, []Group{{id, "Reviewers"}}) || in["finch"] != id || in["wren"] != 0 {
		t.Fatalf("after moving finch in: %+v %v", groups, in)
	}
	// Another signed-in user sees the same group membership, and grouping never bumps revision.
	req, _ := http.NewRequest("GET", r.url+"/api/overview", nil)
	req.Header.Set("X-Amzn-Oidc-Data", albToken(t, r.albKey, testALB, "tom@example.org", time.Now().Add(time.Hour)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var tomOv struct {
		Coworkers []struct {
			ID    string
			Group int64
		}
	}
	json.NewDecoder(resp.Body).Decode(&tomOv)
	resp.Body.Close()
	tomIn := map[string]int64{}
	for _, c := range tomOv.Coworkers {
		tomIn[c.ID] = c.Group
	}
	if tomIn["finch"] != id {
		t.Fatalf("second user sees finch in group %d, want %d", tomIn["finch"], id)
	}
	if afterFinch, _ := r.srv.S.Coworker("finch"); afterFinch.Revision != beforeFinch.Revision {
		t.Fatalf("finch revision changed from %d to %d", beforeFinch.Revision, afterFinch.Revision)
	}
	if code, msg := r.groupCall("/api/coworkers/wren/group", fmt.Sprintf(`{"Group":%d}`, id+1000)); code != 400 || msg != "that group no longer exists" {
		t.Fatalf("move into a group that isn't there: %d %q", code, msg)
	}
	if code, _ := r.groupCall("/api/coworkers/nobody/group", fmt.Sprintf(`{"Group":%d}`, id)); code != 404 {
		t.Fatalf("move a coworker that isn't there: %d", code)
	}

	// A rename that only changes the case is the group's own name, not a taken one.
	if code, msg := r.groupCall(fmt.Sprintf("/api/groups/%d/rename", id), `{"Name":"REVIEWERS"}`); code != 200 {
		t.Fatalf("rename to another case: %d %s", code, msg)
	}
	if code, msg := r.groupCall(fmt.Sprintf("/api/groups/%d/rename", id), `{"Name":"Ops"}`); code != 200 {
		t.Fatalf("rename: %d %s", code, msg)
	}
	if groups, in := r.sidebarGroups(); !slices.Equal(groups, []Group{{id, "Ops"}}) || in["finch"] != id {
		t.Fatalf("after the rename: %+v %v", groups, in)
	}

	if code, msg := r.groupCall("/api/coworkers/finch/group", `{"Group":0}`); code != 200 {
		t.Fatalf("move finch out: %d %s", code, msg)
	}
	r.groupCall("/api/coworkers/wren/group", fmt.Sprintf(`{"Group":%d}`, id))
	if code, msg := r.groupCall(fmt.Sprintf("/api/groups/%d/delete", id), ``); code != 200 {
		t.Fatalf("delete: %d %s", code, msg)
	}
	if groups, in := r.sidebarGroups(); len(groups) != 0 || in["finch"] != 0 || in["wren"] != 0 {
		t.Fatalf("after the delete: %+v %v", groups, in)
	}
	if afterWren, _ := r.srv.S.Coworker("wren"); afterWren.Revision != beforeWren.Revision {
		t.Fatalf("wren revision changed after group delete: %d -> %d", beforeWren.Revision, afterWren.Revision)
	}
	if code, _ := r.groupCall(fmt.Sprintf("/api/groups/%d/delete", id), ``); code != 404 {
		t.Fatalf("delete again: %d", code)
	}

	rows, err := r.srv.S.DB.Query(`SELECT coworker, action, detail FROM audit WHERE action LIKE 'group%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var cw, action, detail string
		rows.Scan(&cw, &action, &detail)
		got = append(got, cw+"|"+action+"|"+detail)
	}
	want := []string{
		"|group create|Reviewers",
		"finch|group|Reviewers",
		"|group rename|Reviewers → REVIEWERS",
		"|group rename|REVIEWERS → Ops",
		"finch|group|no group",
		"wren|group|Ops",
		"|group delete|Ops",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("audit log:\n got %q\nwant %q", got, want)
	}
}
