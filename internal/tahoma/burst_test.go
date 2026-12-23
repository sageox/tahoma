package tahoma

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// A burst of turns across coworkers, served by two Tahoma processes on one database,
// all finish, and no coworker ever runs more than PerCoworker turns at once.
func TestBurstRespectsPerCoworkerCap(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	r.srv.Set.Workers = 8
	r.srv.runTestWorkers(t.Context()) // more workers than newRig started
	newRig(t, r.srv.Set.Data)         // a second process on the same database
	for i := 0; i < 4; i++ {
		r.coworker(fmt.Sprintf("W%d", i), script(emit+`sleep 0.5
`+result("ok")))
	}
	var ids []int64
	for n := 0; n < 24; n++ {
		_, id := r.chat(fmt.Sprintf("w%d", n%4), fmt.Sprintf("job %d", n))
		ids = append(ids, id)
	}
	var maxSeen atomic.Int64
	done := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		for {
			select {
			case <-done:
				return
			default:
			}
			var m int64
			r.srv.S.DB.QueryRow(`SELECT coalesce(max(c),0) FROM (SELECT count(*) c FROM runs WHERE state = 'running' GROUP BY coworker)`).Scan(&m)
			for cur := maxSeen.Load(); m > cur && !maxSeen.CompareAndSwap(cur, m); cur = maxSeen.Load() {
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	for _, id := range ids {
		if run := r.wait(id, "succeeded", "failed"); run.State != "succeeded" {
			t.Fatalf("run %d: %+v", id, run)
		}
	}
	close(done)
	<-pollDone
	if got := maxSeen.Load(); got > int64(r.srv.Set.PerCoworker) {
		t.Fatalf("a coworker ran %d turns at once, cap %d", got, r.srv.Set.PerCoworker)
	}
}
