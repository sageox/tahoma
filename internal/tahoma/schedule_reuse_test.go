package tahoma

import (
	"testing"

	"github.com/google/uuid"
)

func TestV2DashboardScheduleReuse(t *testing.T) {
	t.Parallel()
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) {
		s.Scheduler = "temporal"
		s.Temporal = TemporalSettings{Address: "127.0.0.1:7233", Namespace: "test", Deployment: uuid.NewString()}
	})
	r.coworker("Finch", Config{})
	db := r.srv.S.DB
	a := deliveryActivities{r.srv, db, r.srv.S.owners.scope}
	exec := func(t *testing.T, q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(t, `INSERT INTO revisions(coworker,n,config,author,note,created_at)
		SELECT coworker,2,config::jsonb || '{"tailnet_dm":{"schedules":[8]},"lab":{"schedules":[9]}}'::jsonb,
		'system','grants',1 FROM revisions WHERE coworker='finch' AND n=1`)
	exec(t, `UPDATE coworkers SET revision=2 WHERE id='finch'`)
	for _, tc := range []struct {
		id                    int64
		name, channel, change string
	}{
		{1, "dedicated", "", ""},
		{2, "human reply", "", `INSERT INTO runs(conversation,coworker,revision,trigger_kind,prompt,state,created_at)
			VALUES(?,'finch',2,'human','hello','succeeded',1)`},
		{3, "prior revision", "", `UPDATE runs SET revision=1 WHERE conversation=?`},
		{4, "changed destination", "", `UPDATE conversations SET channel='C1' WHERE id=?`},
		{5, "temporary grant", "", `INSERT INTO tailnet_grants(conversation,tag,allowed_by,until_ts) VALUES(?,'tag:test','user',9999999999)`},
		{6, "pending reminder", "", `INSERT INTO action_inputs(ref,coworker,kind,conversation,setter,prompt,created_at)
			VALUES(gen_random_uuid(),'finch','check_back',?,1,'reminder',1)`},
		{7, "Slack", "C1", ""},
		{8, "standing network grant", "", ""},
		{9, "lab grant", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := offer{Owner: ownerID{a.scope, "schedule", tc.id}, Action: uuid.NewString(), Permit: "ok", RuleHash: "rule", At: now() - 900, Deadline: now() + 120}
			exec(t, `INSERT INTO action_inputs(ref,coworker,schedule_id,kind,prompt,channel,created_by,created_at,rule_hash,permit)
				VALUES(?,'finch',?,'turn','brief',?,'dev:creator',1,'rule','ok')`, p.Action, tc.id, tc.channel)
			fire := func(want string) {
				t.Helper()
				got, err := a.commit(t.Context(), p, "submit")
				if err != nil || got.Result != want {
					t.Fatalf("got %v, %v, want %s", got, err, want)
				}
			}
			fire("queued")
			fire("queued")
			p.At += 300
			fire("busy")
			var first int64
			if err := db.QueryRow(`UPDATE runs SET state='succeeded' WHERE schedule_id=? RETURNING conversation`, tc.id).Scan(&first); err != nil {
				t.Fatal(err)
			}
			if tc.change != "" {
				exec(t, tc.change, first)
			}
			exec(t, `UPDATE conversations SET updated_at=1 WHERE id=?`, first)
			p.At += 300
			fire("queued")
			fire("queued")
			schedulerCount(t, db, 2, `SELECT count(*) FROM runs WHERE schedule_id=? AND trigger_kind='schedule' AND trigger_user='dev:creator'`, tc.id)
			want := 1
			if tc.id == 1 {
				want = 2
				schedulerCount(t, db, 1, `SELECT count(*) FROM conversations WHERE id=? AND updated_at>1`, first)
			}
			schedulerCount(t, db, want, `SELECT count(*) FROM runs WHERE schedule_id=? AND conversation=?`, tc.id, first)
		})
	}
}
