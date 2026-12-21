package tahoma

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Exercise the same app-signature, membership, Slack thread and HTTPS handler
// boundaries used in production, with a real PostgreSQL store and a fake Slack.
func TestLabSlackToWorker(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"*"}
	grant := &LabGrant{Operators: []string{"UBOSS"}, Workloads: []string{"render.pdf", "compile"}}
	token, verifier := RandomToken()
	if err := r.srv.S.SetLabWorker(LabWorker{ID: "worker-a", TokenSHA256: verifier, Workloads: grant.Workloads}); err != nil {
		t.Fatal(err)
	}
	r.coworker("Finch", Config{Lab: grant})
	if err := r.srv.AttachSlackApp("finch", "A_FINCH", "test-bot", "test-signature"); err != nil {
		t.Fatal(err)
	}

	manifest := HashToken("frozen reference occurrence")
	open := func(eventID, channel, ts, parent, msg, user, key string) int {
		t.Helper()
		ev := slackEvent{Type: "app_mention", Channel: channel, User: user, TS: ts, ThreadTS: parent, Text: "<@UROOTBOT> " + msg}
		body, err := json.Marshal(map[string]any{"type": "event_callback", "team_id": r.slack.teamID(), "api_app_id": "A_FINCH", "event_id": eventID, "event": ev})
		if err != nil {
			t.Fatal(err)
		}
		return r.signedPost("/slack/events", string(body), key)
	}
	waitReply := func(thread, want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			for _, p := range r.slack.find("chat.postMessage") {
				if p.Get("thread_ts") == thread && strings.Contains(p.Get("text"), want) {
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("missing Slack reply in %s containing %q", thread, want)
	}
	run := "lab run render.pdf " + manifest
	if code := open("bad-signature", "C1", "10.1", "", run, "UBOSS", "wrong"); code != 401 {
		t.Fatalf("bad signature returned %d", code)
	}
	open("non-manager", "C1", "10.2", "", run, "UOTHER", "test-signature")
	waitReply("10.2", "Only a designated lab operator")
	open("malformed", "C1", "10.3", "", "lab run extra args here now", "UBOSS", "test-signature")
	waitReply("10.3", "MANIFEST_SHA256")
	open("unknown-suite", "C1", "10.4", "", "lab run shell "+manifest, "UBOSS", "test-signature")
	waitReply("10.4", "granted workload")
	var count int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("lab command started %d harness turns: %v", count, err)
	}

	request := func(method, path, credential, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, r.url+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+credential)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(b)
	}
	const next = "/machine/lab/v1/next"
	const result = "/machine/lab/v1/result"
	assertResponse := func(method, path, credential, body string, want int) string {
		t.Helper()
		code, got := request(method, path, credential, body)
		if code != want {
			t.Fatalf("%s %s returned %d (%s); want %d", method, path, code, got, want)
		}
		return got
	}
	machine, err := r.srv.AddMachine("different-machine")
	if err != nil {
		t.Fatal(err)
	}
	assertResponse("GET", next, machine, "", 401)
	assertResponse("GET", "/machine/next", token, "", 401)
	assertResponse("GET", next, token, "", 204)
	open("first", "C1", "11.1", "", run, "UBOSS", "test-signature")
	waitReply("11.1", "#1 · render.pdf · queued")
	open("repeat", "C1", "11.2", "11.1", run, "UBOSS", "test-signature")
	open("elsewhere", "C2", "11.3", "", run, "UBOSS", "test-signature")
	waitReply("11.3", "another thread")
	open("second", "C1", "12.1", "", "lab run compile "+HashToken("another reference"), "UBOSS", "test-signature")
	waitReply("12.1", "compile · queued")
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM lab_jobs`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("%d lab jobs, want 2: %v", count, err)
	}

	evidence := HashToken("private evidence")
	ack := fmt.Sprintf(`{"id":1,"outcome":"failed","evidence_sha256":%q}`, evidence)
	assertResponse("POST", result, token, ack, 409)
	assertResponse("HEAD", next, token, "", 405)
	for range 2 {
		var job labJob
		body := assertResponse("GET", next, token, "", 200)
		if err := json.Unmarshal([]byte(body), &job); err != nil || job != (labJob{ID: 1, Workload: "render.pdf", Manifest: manifest}) {
			t.Fatalf("claim %s: %v", body, err)
		}
	}
	assertResponse("POST", result, token, `{"id":1,"outcome":"passed"}`, 400)
	assertResponse("POST", result, token, `{"id":1,"outcome":"blocked","script":"x"}`, 400)
	assertResponse("POST", result, token, ack+" {}", 400)
	assertResponse("POST", result, machine, ack, 401)
	r.slack.fail.Store("chat.postMessage", "test_notification_lost")
	assertResponse("POST", result, token, ack, 204)
	// Observe the attempted notification, then recover the committed result
	// on a fresh request in the original Slack thread.
	waitReply("11.1", evidence)
	r.slack.fail.Delete("chat.postMessage")
	posts := len(r.slack.find("chat.postMessage"))
	open("recover", "C1", "11.7", "11.1", "lab status 1", "UBOSS", "test-signature")
	deadline := time.Now().Add(5 * time.Second)
	for len(r.slack.find("chat.postMessage")) == posts && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	delivered := r.slack.find("chat.postMessage")
	if len(delivered) <= posts || !strings.Contains(delivered[len(delivered)-1].Get("text"), evidence) {
		t.Fatal("status did not recover the committed evidence")
	}
	assertResponse("POST", result, token, ack, 204)
	assertResponse("POST", result, token, strings.Replace(ack, "failed", "passed", 1), 409)

	open("status", "C2", "13.1", "", "lab status 1", "UBOSS", "test-signature")
	waitReply("13.1", "No such lab job")
	if !strings.Contains(assertResponse("GET", next, token, "", 200), `"workload":"compile"`) {
		t.Fatal("missing second claim")
	}
	// Repeating the Slack retry command creates one new execution for a
	// confirmed failed fixture. A delayed original ACK is still idempotent.
	open("retry1", "C1", "11.8", "11.1", "lab retry 1", "UBOSS", "test-signature")
	open("retry2", "C1", "11.9", "11.1", "lab retry 1", "UBOSS", "test-signature")
	waitReply("11.1", "retry of #1")
	assertResponse("POST", result, token, ack, 204)
	var retries int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM lab_jobs WHERE parent_id=1`).Scan(&retries); err != nil || retries != 1 {
		t.Fatalf("retry commands produced %d children: %v", retries, err)
	}
}

func labHTTP(t *testing.T, url, method, route, token, body string, want int) string {
	t.Helper()
	req, err := http.NewRequest(method, url+"/machine/lab/v1/"+route, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != want {
		t.Fatalf("%s %s: status %d, want %d, response %q, read error %v", method, route, resp.StatusCode, want, data, err)
	}
	return string(data)
}

func registerLab(t *testing.T, s *Store, id string, workloads ...string) (string, LabWorker) {
	t.Helper()
	token, hash := RandomToken()
	w := LabWorker{ID: id, TokenSHA256: hash, Workloads: workloads}
	if err := s.SetLabWorker(w); err != nil {
		t.Fatal(err)
	}
	return token, w
}

func TestLabConcurrentCallersWorkersAndRotation(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	r, other := newServerRig(t, data), newServerRig(t, data)
	for _, rig := range []*rig{r, other} {
		rig.srv.Set.Managers = []string{"U123"}
	}
	g := &LabGrant{Workloads: []string{"alpha", "beta"}, Operators: []string{"U123"}}
	r.coworker("One", Config{Lab: g})
	r.coworker("Two", Config{Lab: g})
	t1, w1 := registerLab(t, r.srv.S, "first", "alpha")
	t2, _ := registerLab(t, r.srv.S, "second", "beta")
	a := labScope{Coworker: "one", Channel: "C", Thread: "T", Actor: "U123"}
	b := a
	b.Coworker = "two"
	digest := HashToken("inputs")
	for _, j := range []struct {
		scope labScope
		name  string
	}{{b, "beta"}, {a, "alpha"}, {b, "alpha"}} {
		msg, err := submitLab(r.srv.S.DB, j.scope, g, j.name, digest)
		if err != nil || !strings.Contains(msg, "queued") {
			t.Fatalf("submit %q: %v", msg, err)
		}
	}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			target := []*rig{r, other}[i%2]
			token := []string{t1, t2}[i%2]
			want := []int64{2, 1}[i%2]
			var job labJob
			body := labHTTP(t, target.url, "GET", "next", token, "", 200)
			if err := json.Unmarshal([]byte(body), &job); err != nil || job.ID != want {
				t.Errorf("claim body=%s err=%v", body, err)
			}
		})
	}
	wg.Wait()
	// Only the assigned worker can ack, including after a new attempt is queued.
	ack := `{"id":2,"outcome":"blocked"}`
	labHTTP(t, other.url, "POST", "result", t2, ack, 409)
	if msg, err := labStatus(r.srv.S.DB, b, g.Workloads, 2); err != nil || !strings.Contains(msg, "No such") {
		t.Fatalf("other caller status %q: %v", msg, err)
	}
	if msg, err := retryLab(r.srv.S.DB, b, g.Workloads, 2); err != nil || !strings.Contains(msg, "requires") {
		t.Fatalf("other caller retry %q: %v", msg, err)
	}
	if err := r.srv.S.DisableLabWorker(w1.ID); err != nil {
		t.Fatal(err)
	}
	labHTTP(t, other.url, "GET", "next", t1, "", 401)
	fresh, hash := RandomToken()
	replacement := w1
	replacement.TokenSHA256 = hash
	if err := r.srv.S.SetLabWorker(replacement); err == nil {
		t.Fatal("replacement inherited outstanding claim after worker disabled")
	}
	if err := r.srv.S.SetLabWorker(w1); err != nil {
		t.Fatal(err)
	}
	labHTTP(t, other.url, "POST", "result", t1, ack, 204)
	if err := r.srv.S.SetLabWorker(replacement); err != nil {
		t.Fatal(err)
	}
	labHTTP(t, r.url, "GET", "next", t1, "", 401)
	if !strings.Contains(labHTTP(t, r.url, "GET", "next", fresh, "", 200), `"id":3`) {
		t.Fatal("rotation lost pending work")
	}
	// Same token cannot be registered for a second identity.
	if err := r.srv.S.SetLabWorker(LabWorker{ID: "third", TokenSHA256: hash, Workloads: []string{"alpha"}}); err == nil {
		t.Fatal("ambiguous token accepted")
	}
}

func TestLabChatAndGrantRevocation(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"*"}
	cfg := script(emit + result("hello"))
	cfg.Lab = &LabGrant{Operators: []string{"UOP"}, Workloads: []string{"test"}}
	r.coworker("Finch", cfg)
	if err := r.srv.AttachSlackApp("finch", "AFINCH", "fake-bot", "fake-signature"); err != nil {
		t.Fatal(err)
	}
	cw, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	r.srv.onSlackMessage(cw, slackEvent{Type: "app_mention", Channel: "C", User: "UOP", TS: "1", Text: "hello"})
	r.wait(1, "succeeded")
	token, _ := registerLab(t, r.srv.S, "worker", "test")
	scope := labScope{Coworker: cw.ID, Channel: "C", Thread: "1", Actor: "UOP"}
	if _, err := submitLab(r.srv.S.DB, scope, cfg.Lab, "test", HashToken("input")); err != nil {
		t.Fatal(err)
	}
	changed := cfg
	changed.Lab = nil
	if _, err = r.srv.S.Revise(cw.ID, "UOP", "self grant change", changed); !errors.Is(err, errLabGrant) {
		t.Fatalf("nonoperator grant mutation: %v", err)
	}
	if _, err = r.srv.S.reviseFrom(cw.ID, "web:admin@example.org", "revoke", changed, -1, 0, dashboardGrantEditor{lab: true}); err != nil {
		t.Fatal(err)
	}
	// Slack captured cw under the old revision. A delayed signed event
	// must re-read the grant even when its oldest thread still exists.
	r.srv.onSlackMessage(cw, slackEvent{Type: "app_mention", Channel: "C", User: "UOP", TS: "2", ThreadTS: "1", Text: "lab status 1"})
	posts := r.slack.find("chat.postMessage")
	if len(posts) == 0 || !strings.Contains(posts[len(posts)-1].Get("text"), "Only a designated") {
		t.Fatal("stale Slack event retained a revoked grant")
	}
	labHTTP(t, r.url, "GET", "next", token, "", 204)
	if _, err = r.srv.S.Revise(cw.ID, "UOP", "stale connection update", cfg); !errors.Is(err, errLabGrant) {
		t.Fatalf("stale grant resurrected: %v", err)
	}
	if err = r.srv.S.RenameCoworker(cw.ID, "Renamed"); err != nil {
		t.Fatal(err)
	}
	var owner string
	if err = r.srv.S.DB.QueryRow(`SELECT coworker FROM lab_jobs WHERE id=1`).Scan(&owner); err != nil || owner != "renamed" {
		t.Fatalf("renamed job %q: %v", owner, err)
	}
	_, ok, err := r.srv.S.DeleteCoworker(owner, nil)
	if !ok || err != nil {
		t.Fatalf("delete coworker: %v", err)
	}
	r.coworker("Renamed", cfg)
	labHTTP(t, r.url, "GET", "next", token, "", 204)
	scope.Coworker = "renamed"
	if msg, err := labStatus(r.srv.S.DB, scope, cfg.Lab.Workloads, 1); err != nil || !strings.Contains(msg, "No such") {
		t.Fatalf("recreated coworker inherited result %q: %v", msg, err)
	}
}

func TestLabTypedSchedule(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	nowTime := time.Now().Truncate(time.Minute)
	last := nowTime.Add(-time.Minute).Unix()
	prompt := "lab run render.pdf " + HashToken("fixed inputs")
	cfg := script(emit + result("chat"))
	r.coworker("Finch", cfg)
	var id int64
	if err := r.srv.S.DB.QueryRow(`INSERT INTO schedules(coworker,cron,prompt,last_fire,created_at) VALUES('finch','* * * * *',?,?,?) RETURNING id`, prompt, last, last).Scan(&id); err != nil {
		t.Fatal(err)
	}
	cfg.Lab = &LabGrant{Workloads: []string{"render.pdf"}, Operators: []string{"UOP"}, Schedules: []int64{id}}
	if _, err := r.srv.S.reviseFrom("finch", "web:admin@example.org", "grant lab schedule", cfg, -1, 0, dashboardGrantEditor{lab: true}); err != nil {
		t.Fatal(err)
	}
	r.srv.Set.Managers = []string{"UOP"}
	if err := r.srv.AttachSlackApp("finch", "A_SCHED", "fake-bot", "fake-signature"); err != nil {
		t.Fatal(err)
	}
	tok, _ := registerLab(t, r.srv.S, "worker", "render.pdf")
	r.srv.tick(nowTime)
	r.srv.tick(nowTime)
	var runs, jobs int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM runs`).Scan(&runs); err != nil || runs != 0 {
		t.Fatalf("typed schedule started %d harness runs: %v", runs, err)
	}
	if !strings.Contains(labHTTP(t, r.url, "GET", "next", tok, "", 200), `"workload":"render.pdf"`) {
		t.Fatal("registered schedule did not dispatch")
	}
	r.srv.tick(nowTime.Add(time.Minute))
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM lab_jobs`).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("overlapping scheduled jobs: %d: %v", jobs, err)
	}
	labHTTP(t, r.url, "POST", "result", tok, `{"id":1,"outcome":"blocked"}`, 204)
	cw, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	r.srv.onSlackMessage(cw, slackEvent{Type: "message", ChannelType: "im", Channel: "DM", TS: "22", Text: fmt.Sprintf("lab schedule-status %d %d", id, nowTime.Unix()), User: "UOP"})
	posts := r.slack.find("chat.postMessage")
	if len(posts) == 0 || !strings.Contains(posts[len(posts)-1].Get("text"), "Lab #1 · render.pdf · blocked") {
		t.Fatal("operator could not recover scheduled outcome")
	}
	msg, err := labScheduleStatus(r.srv.S.DB, "finch", cfg.Lab.Workloads, id, 0, "C-unrelated", false)
	if err != nil || !strings.Contains(msg, "No such") {
		t.Fatalf("shared scheduled status in unrelated channel: %s (%v)", msg, err)
	}
	r.srv.tick(nowTime.Add(2 * time.Minute))
	if !strings.Contains(labHTTP(t, r.url, "GET", "next", tok, "", 200), `"id":2`) {
		t.Fatal("next due fire was lost")
	}
}

func TestLabRecoveryRequiresStoppedWorkerAndExactClaim(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UOP"}
	grant := &LabGrant{Operators: []string{"UOP"}, Workloads: []string{"build"}}
	r.coworker("One", Config{Lab: grant})
	token, w := registerLab(t, r.srv.S, "lab-one", "build")
	scope := labScope{Coworker: "one", Channel: "C", Thread: "1", Actor: "UOP"}
	if _, err := submitLab(r.srv.S.DB, scope, grant, "build", HashToken("input")); err != nil {
		t.Fatal(err)
	}
	labHTTP(t, r.url, "GET", "next", token, "", 200)
	if err := r.srv.S.ResolveLabClaim(w.ID, 1); err == nil {
		t.Fatal("resolved active worker")
	}
	if err := r.srv.S.DisableLabWorker(w.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.S.ResolveLabClaim(w.ID, 2); err == nil {
		t.Fatal("resolved wrong job")
	}
	if err := r.srv.S.ResolveLabClaim(w.ID, 1); err != nil {
		t.Fatal(err)
	}
	if msg, err := labStatus(r.srv.S.DB, scope, grant.Workloads, 1); err != nil || !strings.Contains(msg, "unknown") {
		t.Fatalf("receipt %q: %v", msg, err)
	}
	replacement, hash := RandomToken()
	w.TokenSHA256 = hash
	if err := r.srv.S.SetLabWorker(w); err != nil {
		t.Fatal(err)
	}
	labHTTP(t, r.url, "GET", "next", replacement, "", 204)
	if msg, err := retryLab(r.srv.S.DB, scope, grant.Workloads, 1); err != nil || !strings.Contains(msg, "requires") {
		t.Fatalf("unknown job retry %q: %v", msg, err)
	}
}

func TestLabGrantEditorRequiresExactDashboardIdentity(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"*", "UOP"}
	r.srv.Set.LabAdmins = []string{"authorized@example.org"}
	cfg := Config{Harness: "script", Sandbox: "local", Lab: &LabGrant{Operators: []string{"UOP"}, Workloads: []string{"render.pdf"}}}
	send := func(operation, actor string, body any, want int) {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/", strings.NewReader(string(data)))
		req = withWebUser(req, webUser{Email: actor})
		req.SetPathValue("id", "finch")
		rec := httptest.NewRecorder()
		switch operation {
		case "create":
			r.srv.apiCreate(rec, req)
		case "revise":
			r.srv.apiRevise(rec, req)
		case "rollback":
			r.srv.apiRollback(rec, req)
		}
		if rec.Code != want {
			t.Fatalf("%s as %s: %d, want %d: %s", operation, actor, rec.Code, want, rec.Body)
		}
	}
	create := struct {
		Name string `json:"name"`
		Config
	}{"Finch", cfg}
	send("create", "other@example.org", create, 403)
	send("create", "authorized@example.org", create, 200)
	cfg.Instructions = "updated"
	send("revise", "other@example.org", map[string]any{"config": cfg}, 200)
	cfg.Lab = nil
	send("revise", "other@example.org", map[string]any{"config": cfg}, 403)
	send("revise", "authorized@example.org", map[string]any{"config": cfg}, 200)
	send("rollback", "other@example.org", map[string]any{"revision": 1}, 403)
	send("rollback", "authorized@example.org", map[string]any{"revision": 1}, 200)
	bad := cfg
	bad.Lab = &LabGrant{Workloads: []string{"*"}, Operators: []string{"*"}}
	if err := validate(bad); err == nil {
		t.Fatal("wildcard workloads/operators accepted")
	}
}

func TestLabUngrantableScheduleDoesNotDispatchOrStartHarness(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", script(emit+result("unused")))
	fire := time.Now().Truncate(time.Minute)
	last := fire.Add(-time.Minute).Unix()
	prompt := "lab run build " + HashToken("fixed")
	if _, err := r.srv.S.DB.Exec(`INSERT INTO schedules(coworker,cron,prompt,kind,last_fire,created_at) VALUES('finch','* * * * *',?,'lab',?,?)`, prompt, last, last); err != nil {
		t.Fatal(err)
	}
	r.srv.tick(fire)
	var jobs, runs int
	if err := r.srv.S.DB.QueryRow(`SELECT (SELECT count(*) FROM lab_jobs),(SELECT count(*) FROM runs)`).Scan(&jobs, &runs); err != nil || jobs != 0 || runs != 0 {
		t.Fatalf("ungranted schedule: jobs=%d runs=%d err=%v", jobs, runs, err)
	}
}

func TestLabWorkersCompeteForSharedQueue(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	a, b := newServerRig(t, data), newServerRig(t, data)
	grant := &LabGrant{Operators: []string{"UOP"}, Workloads: []string{"verify"}}
	a.srv.Set.Managers = []string{"UOP"}
	b.srv.Set.Managers = []string{"UOP"}
	a.coworker("Finch", Config{Lab: grant})
	fst, _ := registerLab(t, a.srv.S, "first", "verify")
	snd, _ := registerLab(t, a.srv.S, "second", "verify")
	scope := labScope{Coworker: "finch", Channel: "C", Thread: "1", Actor: "UOP"}
	for _, input := range []string{"manifest-one", "manifest-two"} {
		if _, err := submitLab(a.srv.S.DB, scope, grant, "verify", HashToken(input)); err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var claimed [2]labJob
	for i, worker := range []struct{ url, token string }{{a.url, fst}, {b.url, snd}} {
		wg.Go(func() {
			<-start
			wire := labHTTP(t, worker.url, "GET", "next", worker.token, "", 200)
			if err := json.Unmarshal([]byte(wire), &claimed[i]); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
	if claimed[0].ID == 0 || claimed[1].ID == 0 || claimed[0].ID == claimed[1].ID {
		t.Fatalf("worker assignments are not distinct: %+v", claimed)
	}
	for i, worker := range []struct{ url, token string }{{b.url, fst}, {a.url, snd}} {
		var again labJob
		if err := json.Unmarshal([]byte(labHTTP(t, worker.url, "GET", "next", worker.token, "", 200)), &again); err != nil || again != claimed[i] {
			t.Fatalf("assignment changed at replica boundary: %+v vs %+v (%v)", again, claimed[i], err)
		}
	}
}

// eligibleLabJob read every candidate's config as jsonb, so one config Postgres can't
// parse failed every worker's claim. Now only its coworker's jobs are ineligible, in a
// new claim and in the redelivery of one already claimed.
func TestLabUnreadableConfigHoldsBackOnlyItsCoworker(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	grant := &LabGrant{Operators: []string{"UOP"}, Workloads: []string{"verify"}}
	r.srv.Set.Managers = []string{"UOP"}
	r.coworker("Smith", Config{Lab: grant})
	r.coworker("Finch", Config{Lab: grant})
	submit := func(cw, manifest string) {
		t.Helper()
		if msg, err := submitLab(r.srv.S.DB, labScope{Coworker: cw, Channel: "C", Thread: "1", Actor: "UOP"}, grant, "verify", HashToken(manifest)); err != nil {
			t.Fatal(msg, err)
		}
	}
	held, _ := registerLab(t, r.srv.S, "held", "verify")
	free, _ := registerLab(t, r.srv.S, "free", "verify")
	submit("smith", "one")
	labHTTP(t, r.url, "GET", "next", held, "", 200)
	submit("smith", "two")
	submit("finch", "three")
	// Postgres JSONB rejects NUL directly; a malformed lab field holds back only its coworker's jobs.
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET config = '{"harness":"script","instructions":"a\u0000b"}'::jsonb WHERE coworker = 'smith'`); err == nil {
		t.Fatal("expected revisions.config JSONB to reject \\u0000")
	}
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET config = '{"harness":"script","lab":"bad"}' WHERE coworker = 'smith'`); err != nil {
		t.Fatal(err)
	}
	labHTTP(t, r.url, "GET", "next", held, "", 204)
	var got labJob
	if err := json.Unmarshal([]byte(labHTTP(t, r.url, "GET", "next", free, "", 200)), &got); err != nil {
		t.Fatal(err)
	}
	var cw string
	if err := r.srv.S.DB.QueryRow(`SELECT coworker FROM lab_jobs WHERE id = ?`, got.ID).Scan(&cw); err != nil || cw != "finch" {
		t.Fatalf("the free worker got job %d of %q (%v), want Finch's", got.ID, cw, err)
	}
}

func TestLabApprovalBindsExistingTypedSchedule(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	cfg := Config{Harness: "script", Sandbox: "local"}
	r.coworker("Finch", cfg)
	r.coworker("Wren", cfg)
	const insert = `INSERT INTO schedules(coworker,cron,prompt,last_fire,created_at) VALUES (?,'* * * * *',?,0,0) RETURNING id`
	var foreign, ordinary, ungranted int64
	for _, sc := range []struct {
		owner, prompt string
		id            *int64
	}{{"wren", "lab run build " + HashToken("f"), &foreign}, {"finch", "ordinary task", &ordinary}, {"finch", "lab run other " + HashToken("i"), &ungranted}} {
		if err := r.srv.S.DB.QueryRow(insert, sc.owner, sc.prompt).Scan(sc.id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int64{foreign, ordinary, ungranted, 9999} {
		cfg.Lab = &LabGrant{Workloads: []string{"build"}, Schedules: []int64{id}}
		if _, err := r.srv.S.reviseFrom("finch", "admin", "grant", cfg, -1, 0, dashboardGrantEditor{lab: true}); err == nil {
			t.Fatalf("invalid schedule %d was authorized", id)
		}
	}
}

func TestLabCommandInExistingCoworkerThread(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UOP"}
	cfg := script(emit + result("hello"))
	cfg.Lab = &LabGrant{Operators: []string{"UOP"}, Workloads: []string{"build"}}
	r.coworker("Finch", cfg)
	if err := r.srv.AttachSlackApp("finch", "AFINCH", "fake-bot", "fake-signature"); err != nil {
		t.Fatal(err)
	}
	cw, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	registerLab(t, r.srv.S, "worker", "build")
	r.srv.onSlackMessage(cw, slackEvent{Type: "app_mention", Channel: "C", User: "UOP", TS: "10.1", Text: "hello"})
	r.wait(1, "succeeded")
	r.srv.onSlackMessage(cw, slackEvent{Type: "message", Channel: "C", User: "UOP", TS: "10.2", ThreadTS: "10.1", Text: "lab run build " + HashToken("thread inputs")})
	var jobs, runs int
	if err := r.srv.S.DB.QueryRow(`SELECT (SELECT count(*) FROM lab_jobs),(SELECT count(*) FROM runs)`).Scan(&jobs, &runs); err != nil || jobs != 1 || runs != 1 {
		t.Fatalf("existing thread routed incorrectly: %d jobs, %d runs (%v)", jobs, runs, err)
	}
}

type labReadCheck struct {
	io.Reader
	before func()
}

func (r *labReadCheck) Read(p []byte) (int, error) {
	if r.before != nil {
		r.before()
		r.before = nil
	}
	return r.Reader.Read(p)
}

type labReplyRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *labReplyRecorder) SetReadDeadline(d time.Time) error { w.deadline = d; return nil }

func TestLabResultReadsBeforeLockingRegistration(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	token, w := registerLab(t, r.srv.S, "worker", "build")
	out := &labReplyRecorder{ResponseRecorder: httptest.NewRecorder()}
	checked := false
	receipt := &labReadCheck{Reader: strings.NewReader(`{"id":1,"outcome":"blocked"}`), before: func() {
		checked = true
		if out.deadline.IsZero() {
			t.Fatal("receipt has no read deadline")
		}
		tx, err := r.srv.S.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var id string
		if err := tx.QueryRow(`SELECT id FROM lab_workers WHERE id=? FOR UPDATE NOWAIT`, w.ID).Scan(&id); err != nil {
			t.Fatal("reading an ordinary receipt held its registration lock", err)
		}
	}}
	req := httptest.NewRequest("POST", "/machine/lab/v1/result", receipt)
	req.Header.Set("Authorization", "Bearer "+token)
	r.srv.handleLabResult(out, req)
	if !checked || out.Code != 409 {
		t.Fatalf("checked=%t code=%d", checked, out.Code)
	}
}

func TestLabCommandObservesConcurrentConfigSave(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.srv.Set.Managers = []string{"UOP"}
	cfg := Config{Lab: &LabGrant{Operators: []string{"UOP"}, Workloads: []string{"build"}}}
	r.coworker("Finch", cfg)
	if err := r.srv.AttachSlackApp("finch", "AFINCH", "fake-bot", "fake-signature"); err != nil {
		t.Fatal(err)
	}
	cw, err := r.srv.S.Coworker("finch")
	if err != nil {
		t.Fatal(err)
	}
	registerLab(t, r.srv.S, "worker", "build")
	tx, err := r.srv.S.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO revisions(coworker,n,config,author,note,created_at) SELECT coworker,n+1,config,'editor','concurrent save',created_at FROM revisions WHERE coworker=? AND n=?`, cw.ID, cw.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`UPDATE coworkers SET revision=revision+1 WHERE id=?`, cw.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.srv.onSlackMessage(cw, slackEvent{Type: "app_mention", Channel: "C", User: "UOP", TS: "1", Text: "lab run build " + HashToken("inputs")})
	}()
	// Observe the real waiter on this test's database before publishing the new revision.
	waitBy := time.Now().Add(5 * time.Second)
	for {
		var waiting bool
		if err := r.srv.S.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%FOR SHARE%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(waitBy) {
			t.Fatal("command did not reach the saved revision")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("command did not complete")
	}
	var jobs int
	if err := r.srv.S.DB.QueryRow(`SELECT count(*) FROM lab_jobs`).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("lost command: jobs=%d err=%v", jobs, err)
	}
}
