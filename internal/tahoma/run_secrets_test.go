package tahoma

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStoreRunSecretsSealAndFailClosed(t *testing.T) {
	t.Parallel()
	keyA := bytes.Repeat([]byte{0x42}, 32)
	keyB := bytes.Repeat([]byte{0x99}, 32)

	url := testDatabase(t, t.TempDir())
	st, err := openStore(url, "", keyA, 4, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	otherKey := &Store{DB: st.DB, key: keyB}
	unkeyed := &Store{DB: st.DB}

	if _, err := st.CreateCoworker("Finch", "test", Config{}); err != nil {
		t.Fatal(err)
	}
	conv, err := st.NewConversation("finch", "", "", "run-secrets")
	if err != nil {
		t.Fatal(err)
	}
	makeRun := func() int64 {
		id, err := st.Enqueue(NewRun{Conversation: conv.ID, Coworker: "finch", TriggerKind: "human", TriggerUser: "U1", Prompt: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	run1 := makeRun()
	run2 := makeRun()

	// Values shorter than 8 bytes are ignored (matching scanner.add/issue), including on unkeyed stores.
	if err := st.SaveRunSecret(run1, "SHORT", "1234567"); err != nil {
		t.Fatalf("SaveRunSecret(short): %v", err)
	}
	if err := unkeyed.SaveRunSecret(run1, "SHORT", "1234567"); err != nil {
		t.Fatalf("unkeyed SaveRunSecret(short): %v", err)
	}
	if err := st.SaveRunSecrets(run1, map[string]string{"SHORT": "1234567", "EMPTY": ""}); err != nil {
		t.Fatalf("SaveRunSecrets(short): %v", err)
	}

	const sec1 = "unshaped-api-secret-0001"
	const sec2 = "unshaped-aws-secret-0002"
	const shared = "unshaped-shared-secret-3"

	// Unkeyed store fails closed on eligible writes and reads.
	if err := unkeyed.SaveRunSecret(run1, "API_KEY", sec1); err == nil {
		t.Fatal("unkeyed SaveRunSecret unexpectedly succeeded")
	}
	if err := unkeyed.SaveRunSecrets(run1, map[string]string{"API_KEY": sec1}); err == nil {
		t.Fatal("unkeyed SaveRunSecrets unexpectedly succeeded")
	}
	if got, err := unkeyed.RunSecrets(run1); err == nil || got != nil {
		t.Fatalf("unkeyed RunSecrets = (%v, %v), want fail closed", got, err)
	}

	// Single and batched saves (including duplicate values across names and re-inserts).
	if err := st.SaveRunSecret(run1, "API_KEY", sec1); err != nil {
		t.Fatalf("SaveRunSecret: %v", err)
	}
	if err := st.SaveRunSecret(run1, "API_KEY_DUP", sec1); err != nil {
		t.Fatalf("duplicate SaveRunSecret: %v", err)
	}
	if err := st.SaveRunSecrets(run1, map[string]string{
		"AWS_SECRET_ACCESS_KEY": sec2,
		"SHARED_A":              shared,
		"SHARED_B":              shared,
		"TOO_SHORT":             "abc",
	}); err != nil {
		t.Fatalf("SaveRunSecrets: %v", err)
	}

	// Verify ciphertext and HMAC digest in Postgres do not leak plaintext or unkeyed hashes.
	var digestHex, storedName string
	var rawCipher []byte
	if err := st.DB.QueryRow(`SELECT digest, name, value FROM run_secrets WHERE run_id = ? AND name = 'API_KEY'`, run1).
		Scan(&digestHex, &storedName, &rawCipher); err != nil {
		t.Fatalf("query raw run_secrets: %v", err)
	}
	if bytes.Contains(rawCipher, []byte(sec1)) || string(rawCipher) == sec1 {
		t.Fatal("run_secrets.value contains plaintext secret")
	}
	if len(rawCipher) != len(sec1)+sealedOverhead {
		t.Fatalf("len(run_secrets.value) = %d, want %d", len(rawCipher), len(sec1)+sealedOverhead)
	}
	mac := hmac.New(sha256.New, keyA)
	mac.Write([]byte(strconv.FormatInt(run1, 10) + "\x00" + sec1))
	wantDigest := hex.EncodeToString(mac.Sum(nil))
	if digestHex != wantDigest {
		t.Fatalf("digest = %q, want HMAC %q", digestHex, wantDigest)
	}
	plainSHA := sha256.Sum256([]byte(sec1))
	scopedSHA := sha256.Sum256([]byte(strconv.FormatInt(run1, 10) + "\x00" + sec1))
	if digestHex == sec1 || strings.Contains(digestHex, sec1) ||
		digestHex == hex.EncodeToString(plainSHA[:]) || digestHex == hex.EncodeToString(scopedSHA[:]) {
		t.Fatalf("digest %q must be keyed HMAC, not plaintext or unkeyed SHA-256", digestHex)
	}

	got, err := st.RunSecrets(run1)
	if err != nil {
		t.Fatalf("RunSecrets(run1): %v", err)
	}
	if len(got) != 3 || got[sec1] != "API_KEY" || got[sec2] != "AWS_SECRET_ACCESS_KEY" || got[shared] != "SHARED_B" {
		t.Fatalf("RunSecrets(run1) = %v", got)
	}

	// Wrong key fails closed.
	if res, err := otherKey.RunSecrets(run1); err == nil || res != nil {
		t.Fatalf("otherKey.RunSecrets = (%v, %v), want fail closed", res, err)
	}

	// Swapped run_id AAD fails closed.
	if _, err := st.DB.Exec(`INSERT INTO run_secrets (run_id, digest, name, value) VALUES (?, ?, ?, ?)`,
		run2, "swapped-run", storedName, rawCipher); err != nil {
		t.Fatal(err)
	}
	if res, err := st.RunSecrets(run2); err == nil || res != nil {
		t.Fatalf("swapped run_id RunSecrets = (%v, %v), want fail closed", res, err)
	}
	st.DeleteRunSecrets(run2)

	// Swapped name AAD fails closed.
	if _, err := st.DB.Exec(`INSERT INTO run_secrets (run_id, digest, name, value) VALUES (?, ?, ?, ?)`,
		run2, "swapped-name", "OTHER_KEY", st.seal(runSecretAAD(run2, "API_KEY"), []byte(sec1))); err != nil {
		t.Fatal(err)
	}
	if res, err := st.RunSecrets(run2); err == nil || res != nil {
		t.Fatalf("swapped name RunSecrets = (%v, %v), want fail closed", res, err)
	}
	st.DeleteRunSecrets(run2)

	// Tampered ciphertext fails closed.
	tampered := append([]byte(nil), rawCipher...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := st.DB.Exec(`INSERT INTO run_secrets (run_id, digest, name, value) VALUES (?, ?, ?, ?)`,
		run2, "tampered", "API_KEY", tampered); err != nil {
		t.Fatal(err)
	}
	if res, err := st.RunSecrets(run2); err == nil || res != nil {
		t.Fatalf("tampered RunSecrets = (%v, %v), want fail closed", res, err)
	}
	st.DeleteRunSecrets(run2)

	// Truncated / corrupt row fails closed, and sealed short (< 8 byte) plaintext fails closed.
	if _, err := st.DB.Exec(`INSERT INTO run_secrets (run_id, digest, name, value) VALUES (?, ?, ?, ?)`,
		run2, "short-raw", "API_KEY", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if res, err := st.RunSecrets(run2); err == nil || res != nil {
		t.Fatalf("truncated RunSecrets = (%v, %v), want fail closed", res, err)
	}
	st.DeleteRunSecrets(run2)
	if _, err := st.DB.Exec(`INSERT INTO run_secrets (run_id, digest, name, value) VALUES (?, ?, ?, ?)`,
		run2, "corrupt-plain", "API_KEY", st.seal(runSecretAAD(run2, "API_KEY"), []byte("tiny"))); err != nil {
		t.Fatal(err)
	}
	if res, err := st.RunSecrets(run2); err == nil || res != nil {
		t.Fatalf("corrupt short plaintext RunSecrets = (%v, %v), want fail closed", res, err)
	}
	st.DeleteRunSecrets(run2)

	// DeleteRunSecrets only removes target run's rows.
	if err := st.SaveRunSecret(run2, "KEEP", sec1); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteRunSecrets(run1); err != nil {
		t.Fatal(err)
	}
	if got1, err := st.RunSecrets(run1); err != nil || len(got1) != 0 {
		t.Fatalf("after DeleteRunSecrets(run1) = (%v, %v), want empty", got1, err)
	}
	if got2, err := st.RunSecrets(run2); err != nil || len(got2) != 1 || got2[sec1] != "KEEP" {
		t.Fatalf("run2 after DeleteRunSecrets(run1) = (%v, %v)", got2, err)
	}

	// SweepRunSecrets preserves queued/running runs and deletes succeeded/failed/cancelled runs.
	runRunning := makeRun()
	runDone := makeRun()
	runFailed := makeRun()
	runCancelled := makeRun()
	mustExec(t, st.DB.DB, fmt.Sprintf(`UPDATE runs SET state = 'running' WHERE id = %d`, runRunning))
	mustExec(t, st.DB.DB, fmt.Sprintf(`UPDATE runs SET state = 'succeeded' WHERE id = %d`, runDone))
	mustExec(t, st.DB.DB, fmt.Sprintf(`UPDATE runs SET state = 'failed' WHERE id = %d`, runFailed))
	mustExec(t, st.DB.DB, fmt.Sprintf(`UPDATE runs SET state = 'cancelled' WHERE id = %d`, runCancelled))
	for _, id := range []int64{runRunning, runDone, runFailed, runCancelled} {
		if err := st.SaveRunSecret(id, "API_KEY", fmt.Sprintf("unshaped-secret-%d", id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SweepRunSecrets(); err != nil {
		t.Fatalf("SweepRunSecrets: %v", err)
	}
	for _, id := range []int64{run2, runRunning} {
		if got, err := st.RunSecrets(id); err != nil || len(got) != 1 {
			t.Fatalf("live run %d after SweepRunSecrets = (%v, %v), want 1", id, got, err)
		}
	}
	for _, id := range []int64{runDone, runFailed, runCancelled} {
		if got, err := st.RunSecrets(id); err != nil || len(got) != 0 {
			t.Fatalf("ended run %d after SweepRunSecrets = (%v, %v), want 0", id, got, err)
		}
	}

	// ON DELETE CASCADE removes run_secrets when the parent run is deleted.
	mustExec(t, st.DB.DB, fmt.Sprintf(`DELETE FROM runs WHERE id = %d`, runRunning))
	var cnt int
	if err := st.DB.QueryRow(`SELECT count(*) FROM run_secrets WHERE run_id = ?`, runRunning).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("run_secrets after run delete = %d (%v), want 0", cnt, err)
	}
}

func TestMidTurnSecretRotationScannedByTools(t *testing.T) {
	t.Parallel()
	const (
		oldSecret = "old-unshaped-secret-0001"
		newSecret = "new-unshaped-secret-0002"
	)
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")

	r := newRigWith(t, t.TempDir(), func(s *Settings) {
		s.Managers = []string{"U1"}
	})
	r.coworker("Finch", Config{
		Args: []string{emit + fmt.Sprintf(`touch %q; while [ ! -f %q ]; do sleep .05; done`+"\n", started, release) + result("done")},
	})
	r.slackApp("finch", "A_FINCH", "UFINCH")
	if err := r.srv.S.SetSecret("finch", "API_KEY", oldSecret); err != nil {
		t.Fatal(err)
	}

	r.eventTo("finch", "A_FINCH", "Ev1", map[string]any{
		"type": "app_mention", "user": "U1", "channel": "C1", "ts": "700.1", "text": "<@UFINCH> check status",
	})
	run := r.runsOf("finch", 1)[0]
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn never started")
		}
	}

	// Verify the starting secret is persisted encrypted (no plaintext in value or digest).
	var digestHex string
	var rawVal []byte
	if err := r.srv.S.DB.QueryRow(`SELECT digest, value FROM run_secrets WHERE run_id = ? AND name = 'API_KEY'`, run.ID).
		Scan(&digestHex, &rawVal); err != nil {
		t.Fatalf("run_secrets missing starting secret: %v", err)
	}
	if bytes.Contains(rawVal, []byte(oldSecret)) || strings.Contains(digestHex, oldSecret) {
		t.Fatal("run_secrets leaked plaintext in value or digest")
	}

	// Rotate the stored secret mid-turn while the sandbox still holds oldSecret.
	if err := r.srv.S.SetSecret("finch", "API_KEY", newSecret); err != nil {
		t.Fatal(err)
	}

	// Tools (post_message, send_dm, set_status) must refuse and flag BOTH oldSecret and newSecret.
	for _, secretVal := range []string{oldSecret, newSecret} {
		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"post_message", map[string]any{"channel": "C1", "text": "leaking " + secretVal}},
			{"send_dm", map[string]any{"user": "UONCALL", "text": "leaking " + secretVal}},
			{"set_status", map[string]any{"light": "stuck", "headline": "error with " + secretVal}},
		} {
			r.srv.S.DB.Exec(`UPDATE runs SET flagged = '' WHERE id = ?`, run.ID)
			out, isErr := r.callTool(run.ID, tc.tool, tc.args)
			if !isErr || !strings.Contains(out, "credential") {
				t.Fatalf("%s(%s): got %q (isErr=%v), want credential refusal", tc.tool, secretVal, out, isErr)
			}
			if cur, _ := r.srv.S.Run(run.ID); cur.Flagged != "API_KEY" {
				t.Fatalf("%s(%s): flagged = %q, want API_KEY", tc.tool, secretVal, cur.Flagged)
			}
		}
	}
	if posts := r.slack.find("chat.postMessage"); len(posts) != 0 {
		t.Fatalf("refused messages still posted to Slack: %v", posts)
	}
	if st, _, _ := r.srv.S.Status(run.Conversation); st != nil {
		t.Fatalf("refused status was saved: %+v", st)
	}

	// Clean status succeeds, then let the turn finish and verify run_secrets cleanup.
	if out, isErr := r.callTool(run.ID, "set_status", map[string]any{"light": "moving", "headline": "Checking logs"}); isErr {
		t.Fatalf("clean set_status failed: %s", out)
	}
	os.WriteFile(release, nil, 0o600)
	if got := r.wait(run.ID, "succeeded", "failed"); got.State != "succeeded" {
		t.Fatalf("run %s: %s", got.State, got.Error)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var cnt int
		r.srv.S.DB.QueryRow(`SELECT count(*) FROM run_secrets WHERE run_id = ?`, run.ID).Scan(&cnt)
		if cnt == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run_secrets still has %d rows after finish", cnt)
		}
	}
}

func TestCrossProcessToolScannerAndLeaseTakeover(t *testing.T) {
	t.Parallel()
	const (
		startSecret   = "hd-start-unshaped-secret-1111"
		issuedSecret  = "hd-issued-unshaped-secret-2222"
		rotatedSecret = "hd-rotated-unshaped-secret-3333"
	)
	data := t.TempDir()
	sharedKey := strings.Repeat("5a", 32)
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0o600) })

	a := newRigWith(t, data, func(s *Settings) {
		s.SecretKey = sharedKey
	})
	b := newServerRigWith(t, data, func(s *Settings) {
		s.SecretKey = sharedKey
	})

	a.coworker("Finch", Config{
		Args: []string{emit + fmt.Sprintf(`touch %q; while [ ! -f %q ]; do sleep .05; done`+"\n", started, release) + result("done")},
	})
	a.slackApp("finch", "A_FINCH", "UFINCH")
	if err := a.srv.S.SetSecret("finch", "API_KEY", startSecret); err != nil {
		t.Fatal(err)
	}

	a.eventTo("finch", "A_FINCH", "Ev1", map[string]any{
		"type": "app_mention", "user": "U1", "channel": "C1", "ts": "701.1", "text": "<@UFINCH> go",
	})
	run := a.runsOf("finch", 1)[0]
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn never started")
		}
	}

	// Server A issues a mid-turn unshaped credential and the coworker secret rotates.
	a.srv.issue(run.ID, "AWS_SECRET_ACCESS_KEY", issuedSecret)
	if err := a.srv.S.SetSecret("finch", "API_KEY", rotatedSecret); err != nil {
		t.Fatal(err)
	}

	// Server B has an empty in-memory issued map, yet catches startSecret, issuedSecret, and rotatedSecret.
	if local, _ := b.srv.localIssuedTo(run.ID); len(local) != 0 {
		t.Fatalf("Server B localIssuedTo unexpectedly non-empty: %v", local)
	}
	scB, err := b.srv.toolScanner(run, "")
	if err != nil {
		t.Fatalf("Server B toolScanner: %v", err)
	}
	for _, tc := range []struct {
		secret, wantHit string
	}{
		{startSecret, "API_KEY"},
		{issuedSecret, "AWS_SECRET_ACCESS_KEY"},
		{rotatedSecret, "API_KEY"},
	} {
		if _, hits := scB.maskText("value=" + tc.secret); len(hits) != 1 || hits[0] != tc.wantHit {
			t.Fatalf("Server B toolScanner(%q) hits = %v, want [%s]", tc.secret, hits, tc.wantHit)
		}
	}

	// Calling an MCP tool served by Server B refuses and flags both Server A's startSecret and issuedSecret.
	for _, tc := range []struct {
		secret, wantFlag string
	}{
		{startSecret, "API_KEY"},
		{issuedSecret, "AWS_SECRET_ACCESS_KEY"},
	} {
		b.srv.S.DB.Exec(`UPDATE runs SET flagged = '' WHERE id = ?`, run.ID)
		out, isErr := b.callTool(run.ID, "set_status", map[string]any{"light": "stuck", "headline": "leaked " + tc.secret})
		if !isErr || !strings.Contains(out, "credential") {
			t.Fatalf("Server B set_status(%s): got %q (isErr=%v), want credential refusal", tc.secret, out, isErr)
		}
		if cur, _ := b.srv.S.Run(run.ID); cur.Flagged != tc.wantFlag {
			t.Fatalf("Server B set_status(%s): flagged = %q, want %s", tc.secret, cur.Flagged, tc.wantFlag)
		}
	}

	// Simulate Server A losing its lease: run_secrets persists while the run is live.
	a.srv.leaseLost(run)
	if got := b.srv.issuedTo(run.ID); got[startSecret] != "API_KEY" || got[issuedSecret] != "AWS_SECRET_ACCESS_KEY" {
		t.Fatalf("after leaseLost, Server B issuedTo = %v", got)
	}

	// Let the run finish and confirm run_secrets rows are removed.
	os.WriteFile(release, nil, 0o600)
	if got := a.wait(run.ID, "succeeded", "failed"); got.State != "succeeded" {
		t.Fatalf("run %s: %s", got.State, got.Error)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var cnt int
		b.srv.S.DB.QueryRow(`SELECT count(*) FROM run_secrets WHERE run_id = ?`, run.ID).Scan(&cnt)
		if cnt == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run_secrets still has %d rows after finish", cnt)
		}
	}

	// If a process crashed before finish, Server B's sweepIssued (even with empty local issued)
	// removes orphaned rows for non-live runs.
	parked := a.parkedRun("finch", "human", "U1")
	a.srv.issue(parked, "AWS_SECRET_ACCESS_KEY", "hd-crashed-secret-4444")
	a.srv.S.DB.Exec(`UPDATE runs SET state = 'failed' WHERE id = ?`, parked)
	b.srv.sweepIssued()
	if got := b.srv.issuedTo(parked); len(got) != 0 {
		t.Fatalf("after Server B sweepIssued, got = %v, want empty", got)
	}
	var orphanCnt int
	if err := b.srv.S.DB.QueryRow(`SELECT count(*) FROM run_secrets WHERE run_id = ?`, parked).Scan(&orphanCnt); err != nil || orphanCnt != 0 {
		t.Fatalf("run_secrets remaining after Server B sweepIssued = %d (%v), want 0", orphanCnt, err)
	}
}

func TestCrossProcessTailAndDropScannerCatchesIssuedSecret(t *testing.T) {
	t.Parallel()
	const crossSecret = "hd-cross-proc-unshaped-secret-9999"
	data := t.TempDir()
	sharedKey := strings.Repeat("7c", 32)
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	oversizedPath := filepath.Join(dir, "oversized.txt")
	oversizedLine := `{"type":"assistant","message":{"content":[{"type":"text","text":"` +
		strings.Repeat("a", maxTailLineBytes+64) + crossSecret + `"}]}}` + "\n"
	if err := os.WriteFile(oversizedPath, []byte(oversizedLine), 0o600); err != nil {
		t.Fatal(err)
	}

	a := newRigWith(t, data, func(s *Settings) {
		s.SecretKey = sharedKey
	})
	b := newServerRigWith(t, data, func(s *Settings) {
		s.SecretKey = sharedKey
	})

	// 1. Oversized output line (dropScanner) catches Server B's issued secret.
	a.coworker("Finch", script(emit+fmt.Sprintf(`touch %q; while [ ! -f %q ]; do sleep .05; done
cat %q
printf '{"type":"result","subtype":"success","session_id":"%%s","result":"done clean"}\n' "$sid"
`, started, release, oversizedPath)))

	_, runID := a.chat("finch", "stream oversized output")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn never started")
		}
	}

	// Server B handles an out-of-process tool issuance (e.g. aws_credentials) that Server A's
	// local in-memory map never saw.
	b.srv.issue(runID, "AWS_SECRET_ACCESS_KEY", crossSecret)
	if local, _ := a.srv.localIssuedTo(runID); local[crossSecret] != "" {
		t.Fatalf("Server A unexpectedly already had crossSecret locally")
	}

	os.WriteFile(release, nil, 0o600)
	got := a.wait(runID, "succeeded", "failed")
	if got.State != "succeeded" {
		t.Fatalf("run %s: %s", got.State, got.Error)
	}
	if !strings.Contains(got.Flagged, "AWS_SECRET_ACCESS_KEY") {
		t.Fatalf("oversized dropped line containing Server B's secret was not flagged: flagged=%q", got.Flagged)
	}

	// 2. Normal streamed events and final result also mask and flag Server B's issued secret.
	const crossEventSecret = "hd-cross-proc-event-secret-8888"
	started2, release2 := filepath.Join(dir, "started2"), filepath.Join(dir, "release2")
	a.coworker("Wren", script(emit+fmt.Sprintf(`touch %q; while [ ! -f %q ]; do sleep .05; done
printf '{"type":"assistant","message":{"content":[{"type":"text","text":"key is %s"}]}}\n'
printf '{"type":"result","subtype":"success","session_id":"%%s","result":"Answer: %s"}\n' "$sid"
`, started2, release2, crossEventSecret, crossEventSecret)))

	_, runID2 := a.chat("wren", "stream normal output")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(started2); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn 2 never started")
		}
	}

	b.srv.issue(runID2, "AWS_SECRET_ACCESS_KEY", crossEventSecret)
	os.WriteFile(release2, nil, 0o600)
	got2 := a.wait(runID2, "succeeded", "failed")
	if got2.State != "succeeded" || got2.Result != "Answer: [redacted AWS_SECRET_ACCESS_KEY]" {
		t.Fatalf("run 2 = %+v", got2)
	}
	if !strings.Contains(got2.Flagged, "AWS_SECRET_ACCESS_KEY") {
		t.Fatalf("normal events containing Server B's secret were not flagged: flagged=%q", got2.Flagged)
	}
	var leaked int
	a.srv.S.DB.QueryRow(`SELECT count(*) FROM events WHERE run = ? AND position(? in data) > 0`, runID2, crossEventSecret).Scan(&leaked)
	if leaked != 0 {
		t.Fatalf("%d events in DB still contain unredacted cross-process secret", leaked)
	}
}

func TestRunSecretCacheAvoidsPerEventQueries(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	r.coworker("Finch", Config{})
	runID := r.parkedRun("finch", "human", "U1")

	clk := newFakeClock(time.Unix(1800000000, 0))
	r.srv.Set.Clock = clk

	const secA = "hd-initial-secret-0001"
	const secB = "hd-remote-secret-0002"
	const secC = "hd-local-secret-0003"
	if err := r.srv.S.SaveRunSecret(runID, "API_KEY", secA); err != nil {
		t.Fatal(err)
	}

	cache := r.srv.newRunSecretCache(runID)
	sc := newScanner(nil)
	sc.more = cache.get
	sc.refresh = cache.invalidate

	if got, hits := sc.maskText("val=" + secA); len(hits) != 1 || got != "val=[redacted API_KEY]" {
		t.Fatalf("initial maskText = (%q, %v)", got, hits)
	}
	cache.mu.Lock()
	firstFetch := cache.lastFetch
	cache.mu.Unlock()
	if firstFetch.IsZero() {
		t.Fatal("expected initial get() to fetch from Postgres")
	}

	// Save a remote secret directly in DB (bypassing local issued map). Within TTL and before
	// invalidate(), cache serves the cached snapshot without hitting Postgres on repeated scans.
	if err := r.srv.S.SaveRunSecret(runID, "REMOTE_KEY", secB); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if _, hits := sc.maskText("val=" + secB); len(hits) != 0 {
			t.Fatalf("expected cached batch snapshot within TTL before invalidate, got hits=%v", hits)
		}
	}
	cache.mu.Lock()
	afterCachedReads := cache.lastFetch
	cache.mu.Unlock()
	if !afterCachedReads.Equal(firstFetch) {
		t.Fatalf("cache re-queried Postgres within TTL without invalidate: %v != %v", afterCachedReads, firstFetch)
	}

	// Local in-process issue() is reflected immediately via issuedGen without hitting Postgres.
	r.srv.issue(runID, "LOCAL_KEY", secC)
	if got, hits := sc.maskText("val=" + secC); len(hits) != 1 || got != "val=[redacted LOCAL_KEY]" {
		t.Fatalf("in-process issue not immediately visible: (%q, %v)", got, hits)
	}
	cache.mu.Lock()
	afterLocalIssue := cache.lastFetch
	cache.mu.Unlock()
	if !afterLocalIssue.Equal(firstFetch) {
		t.Fatalf("in-process issue unexpectedly triggered DB refresh: %v != %v", afterLocalIssue, firstFetch)
	}

	// invalidate() (called once per non-empty tail batch) immediately picks up secB from Postgres.
	sc.invalidate()
	if got, hits := sc.maskText("val=" + secB); len(hits) != 1 || got != "val=[redacted REMOTE_KEY]" {
		t.Fatalf("after invalidate, remote secret not found: (%q, %v)", got, hits)
	}
	cache.mu.Lock()
	afterInvalidate := cache.lastFetch
	cache.mu.Unlock()

	// TTL expiry also refreshes from Postgres even without invalidate().
	const secD = "hd-ttl-secret-0004"
	if err := r.srv.S.SaveRunSecret(runID, "TTL_KEY", secD); err != nil {
		t.Fatal(err)
	}
	clk.Advance(runSecretRefreshTTL + time.Millisecond)
	if got, hits := sc.maskText("val=" + secD); len(hits) != 1 || got != "val=[redacted TTL_KEY]" {
		t.Fatalf("after TTL expiry, remote secret not found: (%q, %v)", got, hits)
	}
	cache.mu.Lock()
	afterTTL := cache.lastFetch
	cache.mu.Unlock()
	if !afterTTL.After(afterInvalidate) {
		t.Fatalf("expected TTL expiry to update lastFetch (%v > %v)", afterTTL, afterInvalidate)
	}
}

func TestRunSecretsFailClosedOnSaveFailure(t *testing.T) {
	t.Parallel()

	t.Run("awsCredentials_withholds_file_on_keyless_store", func(t *testing.T) {
		t.Parallel()
		r := newRigWith(t, t.TempDir(), func(s *Settings) {
			s.AWSAccounts = map[string]string{"prod": prodGrantRole}
			s.AWSRegion = "us-west-2"
		})
		r.srv.assumeRole = func(_ context.Context, role, session string, _ sessionPolicy) (awsCredential, error) {
			return awsCredential{
				KeyID:   testAWSKey,
				Secret:  "aws-secret-failclosed-9999",
				Token:   "aws-session-tok-failclosed-9999",
				Expires: time.Now().Add(time.Hour),
			}, nil
		}
		r.coworker("Wren", Config{
			Args: []string{emit + `printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok"}\n' "$sid"`},
			AWS:  map[string]AWSGrant{"prod": awsRead},
		})
		_, initID := r.chat("wren", "boot sandbox")
		initRun := r.wait(initID, "succeeded")
		sb, err := r.srv.runSandbox(context.Background(), initRun)
		if err != nil {
			t.Fatal(err)
		}

		runID := r.parkedRun("wren", "schedule", "")
		credFile := filepath.Join(sb.Home(), "runs", itoa(runID), awsCredentialsName)

		r.srv.S.key = nil
		out, isErr := r.callTool(runID, "aws_credentials", nil)
		if !isErr {
			t.Fatalf("expected aws_credentials to fail closed without store key, got ok: %s", out)
		}
		if strings.Contains(out, "profiles prod") {
			t.Fatalf("aws_credentials reported success on SaveRunSecret error: %s", out)
		}
		if _, statErr := os.Stat(credFile); !os.IsNotExist(statErr) {
			t.Fatalf("aws_credentials wrote %s despite SaveRunSecret failure (statErr=%v)", credFile, statErr)
		}
		var persisted int
		if err := r.srv.S.DB.QueryRow(`SELECT COUNT(*) FROM run_secrets WHERE run_id = ?`, runID).Scan(&persisted); err != nil {
			t.Fatal(err)
		}
		if persisted != 0 {
			t.Fatalf("run_secrets persisted %d rows despite keyless store", persisted)
		}
	})

	t.Run("attempt_fails_closed_when_issueSecrets_fails", func(t *testing.T) {
		t.Parallel()
		r := newServerRig(t, t.TempDir())
		marker := filepath.Join(t.TempDir(), "harness-launched")
		r.coworker("Wren", Config{
			Args: []string{emit + "touch " + marker + "\n" + `printf '{"type":"result","subtype":"success","session_id":"%s","result":"ok"}\n' "$sid"`},
		})
		if err := r.srv.S.SetSecret("wren", "API_KEY", "start-secret-attempt-failclosed"); err != nil {
			t.Fatal(err)
		}
		conv, err := r.srv.S.NewConversation("wren", "", "", "attempt fail closed")
		if err != nil {
			t.Fatal(err)
		}
		runID, err := r.srv.S.Enqueue(NewRun{
			Conversation: conv.ID,
			Coworker:     "wren",
			TriggerKind:  "human",
			TriggerUser:  "U1",
			Prompt:       "hello",
		})
		if err != nil {
			t.Fatal(err)
		}
		claimed, _, err := r.srv.S.Claim("boot-failclosed", 1)
		if err != nil || claimed.ID != runID {
			t.Fatalf("Claim = (%d, %v), want run %d", claimed.ID, err, runID)
		}

		// Force SaveRunSecrets to fail at the DB layer while leaving coworker secret decryption intact.
		if _, err := r.srv.S.DB.Exec(`
			CREATE OR REPLACE FUNCTION deny_run_secrets() RETURNS trigger AS $$
			BEGIN
				RAISE EXCEPTION 'run_secrets write denied';
			END;
			$$ LANGUAGE plpgsql;
			CREATE TRIGGER deny_run_secrets_ins BEFORE INSERT ON run_secrets
			FOR EACH ROW EXECUTE FUNCTION deny_run_secrets();
		`); err != nil {
			t.Fatal(err)
		}

		out := r.srv.attempt(context.Background(), claimed, false)
		if out.state != "retry" {
			t.Fatalf("expected attempt to return state=retry on issueSecrets failure, got %+v", out)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("harness launched despite issueSecrets failure (statErr=%v)", statErr)
		}
		var persisted int
		if err := r.srv.S.DB.QueryRow(`SELECT COUNT(*) FROM run_secrets WHERE run_id = ?`, claimed.ID).Scan(&persisted); err != nil {
			t.Fatal(err)
		}
		if persisted != 0 {
			t.Fatalf("run_secrets persisted %d rows despite trigger failure", persisted)
		}
	})
}

func TestRunSecretsFailClosedOnLoadFailure(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	syncDir := t.TempDir()
	readyFile := filepath.Join(syncDir, "ready")
	goFile := filepath.Join(syncDir, "go")

	r.coworker("Wren", Config{
		Args: []string{emit +
			"touch " + readyFile + "\n" +
			"while [ ! -f " + goFile + " ]; do sleep 0.02; done\n" +
			`printf '{"type":"assistant","message":{"content":[{"type":"text","text":"should not be stored without scan"}]}}\n'` + "\n" +
			`printf '{"type":"result","subtype":"success","session_id":"%s","result":"done"}\n' "$sid"`},
	})
	if err := r.srv.S.SetSecret("wren", "API_KEY", "start-secret-corrupt-test"); err != nil {
		t.Fatal(err)
	}
	r.slackApp("wren", "A_WREN", "UWREN")

	// Start a run via parkedRun to verify toolScanner, outgoing, set_status, replyCalling, and /api/stage.
	parkedID := r.parkedRun("wren", "schedule", "")
	parkedRun, err := r.srv.S.Run(parkedID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.srv.issue(parkedID, "ISSUED_KEY", "issued-secret-corrupt-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.S.AddEvent(parkedID, 1, 1, "text", map[string]any{"type": "text", "text": "seeded stage event"}); err != nil {
		t.Fatal(err)
	}
	// Corrupt the sealed row in Postgres.
	if _, err := r.srv.S.DB.Exec(`UPDATE run_secrets SET value = decode('deadbeef', 'hex') WHERE run_id = ?`, parkedID); err != nil {
		t.Fatal(err)
	}

	if _, err := r.srv.toolScanner(parkedRun, ""); err == nil {
		t.Fatal("expected toolScanner to fail closed on corrupt run_secrets row")
	}
	if _, _, err := r.srv.outgoing(parkedRun, "", "clean outgoing text"); err == nil {
		t.Fatal("expected outgoing to fail closed on corrupt run_secrets row")
	}
	if out, isErr := r.callTool(parkedID, "set_status", map[string]any{"light": "working", "headline": "clean headline"}); !isErr {
		t.Fatalf("expected set_status to fail closed on corrupt run_secrets row, got ok: %s", out)
	}
	slackConv := Conversation{ID: parkedRun.Conversation, Coworker: "wren", Channel: "C1", Thread: "40.1"}
	if r.srv.replyCalling(parkedRun, slackConv, "clean reply", true) {
		t.Fatal("expected replyCalling to fail closed and return false on corrupt run_secrets row")
	}
	if cache := r.srv.newRunSecretCache(parkedID); cache.sync() == nil {
		t.Fatal("expected runSecretCache.sync() to fail closed on corrupt run_secrets row")
	}
	resp, err := r.ui("GET", "/api/stage", "")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 500 {
		t.Fatalf("GET /api/stage status = %d on corrupt run_secrets row, want 500", resp.StatusCode)
	}

	// Verify tail + attempt fail closed when output arrives while run_secrets is unreadable.
	conv, err := r.srv.S.NewConversation("wren", "", "", "tail corrupt test")
	if err != nil {
		t.Fatal(err)
	}
	tailID, err := r.srv.S.Enqueue(NewRun{
		Conversation: conv.ID,
		Coworker:     "wren",
		TriggerKind:  "human",
		TriggerUser:  "U1",
		Prompt:       "emit output",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, _, err := r.srv.S.Claim("boot-tail", 2)
	if err != nil || claimed.ID != tailID {
		t.Fatalf("Claim = (%d, %v), want run %d", claimed.ID, err, tailID)
	}
	outCh := make(chan outcome, 1)
	go func() {
		outCh <- r.srv.attempt(context.Background(), claimed, false)
	}()

	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for harness script to reach ready marker")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Corrupt tailID's run_secrets mid-turn before the script emits assistant output.
	if _, err := r.srv.S.DB.Exec(`UPDATE run_secrets SET value = decode('deadbeef', 'hex') WHERE run_id = ?`, tailID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goFile, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := <-outCh
	if out.state != "retry" {
		t.Fatalf("expected attempt/tail to fail closed with state=retry on corrupt run_secrets, got %+v", out)
	}
	var leaked int
	if err := r.srv.S.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE run = ? AND data LIKE '%should not be stored without scan%'`, tailID).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("tail persisted %d unscanned event(s) despite corrupt run_secrets", leaked)
	}
}

func TestRunSecretCacheZeroAllocAndGenFastPath(t *testing.T) {
	// Not parallel: testing.AllocsPerRun measures runtime MemStats reliably.
	r := newServerRig(t, t.TempDir())
	r.coworker("Wren", Config{Args: []string{"true"}})
	runID := r.parkedRun("wren", "schedule", "")

	if err := r.srv.issue(runID, "KEY_1", "local-issued-secret-val-1"); err != nil {
		t.Fatal(err)
	}
	cache := r.srv.newRunSecretCache(runID)
	if err := cache.sync(); err != nil {
		t.Fatal(err)
	}

	var gotLen int
	allocs := testing.AllocsPerRun(100, func() {
		gotLen = len(cache.get())
	})
	if gotLen != 1 {
		t.Fatalf("cache.get() len = %d, want 1", gotLen)
	}
	if allocs != 0 {
		t.Fatalf("cache.get() fast path allocated %.1f times/run, want 0", allocs)
	}

	// Issuing a second secret increments issuedGen, causing cache.get() to rebuild once then return to 0 allocs.
	if err := r.srv.issue(runID, "KEY_2", "local-issued-secret-val-2"); err != nil {
		t.Fatal(err)
	}
	if got := cache.get(); len(got) != 2 {
		t.Fatalf("cache.get() after in-process issue len = %d, want 2", len(got))
	}
	allocsAfter := testing.AllocsPerRun(100, func() {
		gotLen = len(cache.get())
	})
	if gotLen != 2 {
		t.Fatalf("cache.get() len after rebuild = %d, want 2", gotLen)
	}
	if allocsAfter != 0 {
		t.Fatalf("cache.get() fast path after rebuild allocated %.1f times/run, want 0", allocsAfter)
	}
}
