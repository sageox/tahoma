package tahoma

// How a deletion decides which sandboxes it owes a Remove, and who may reuse their names.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func removalIntents(t *testing.T, r *rig) []sandboxRemoval {
	t.Helper()
	rows, err := r.srv.S.DB.Query(`SELECT v FROM kv WHERE k LIKE 'sandbox.remove.%' ORDER BY v::jsonb->>'provider', v::jsonb->>'image'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []sandboxRemoval
	for rows.Next() {
		var v string
		var rem sandboxRemoval
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(v), &rem); err != nil {
			t.Fatal(err)
		}
		out = append(out, rem)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func removalImages(intents []sandboxRemoval) []string {
	var out []string
	for _, rem := range intents {
		out = append(out, rem.Image)
	}
	return out
}

func useInventory(r *rig, provider string) *inventoryProvider {
	p := &inventoryProvider{live: map[string]bool{}}
	r.srv.providers[provider] = p
	return p
}

func revise(t *testing.T, r *rig, id string, cfg Config) {
	t.Helper()
	cfg.Harness = "script"
	if _, err := r.srv.S.Revise(id, "test", "change", cfg); err != nil {
		t.Fatal(err)
	}
}

// Two coworkers of one name created within a second share a sandbox name, so the second
// is refused while the first one's sandbox is still being removed: that Remove would
// otherwise destroy the new one's sandbox.
func TestCreateIsRefusedWhileItsSandboxNameIsBeingRemoved(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Now())
	r := newServerRigWith(t, t.TempDir(), func(s *Settings) { s.Clock = clock })
	useInventory(r, "rex")
	cfg := Config{Harness: "script", Sandbox: "rex", Image: "mac.example.ts.net"}
	r.coworker("Finch", cfg)
	if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
		t.Fatal(err)
	}
	before := removalIntents(t, r)

	_, err := r.srv.S.CreateCoworker("Finch", "test", cfg)
	if msg, public := publicMessage(err); !public || !strings.Contains(msg, "still removing the sandbox") {
		t.Fatalf("create in the same second: %v, want it refused", err)
	}
	if r.exists("finch") {
		t.Fatal("refused coworker was created")
	}
	if after := removalIntents(t, r); !slices.Equal(after, before) {
		t.Fatalf("intent changed from %+v to %+v", before, after)
	}

	clock.Advance(time.Second)
	if _, err := r.srv.S.CreateCoworker("Finch", "test", cfg); err != nil {
		t.Fatalf("create a second later: %v", err)
	}
}

// A revision saved while the delete waits for a turn is deleted with the rows, so its
// sandbox must get an intent too.
func TestRemovalCoversARevisionSavedWhileTheDeleteWaits(t *testing.T) {
	t.Parallel()
	r := newRig(t, t.TempDir())
	useInventory(r, "rex")
	r.coworker("Finch", Config{Sandbox: "rex", Image: "one.example.ts.net"})
	r.parkedRun("finch", "human", "U1")
	done := make(chan error, 1)
	go func() {
		_, err := r.srv.DeleteCoworker("finch", "test")
		done <- err
	}()
	var cancelled bool
	for deadline := time.Now().Add(10 * time.Second); !cancelled && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		r.srv.S.DB.QueryRow(`SELECT bool_or(cancel) FROM runs WHERE coworker = 'finch' AND state = 'running'`).Scan(&cancelled)
	}
	if !cancelled {
		t.Fatal("the delete never cancelled the running turn")
	}
	revise(t, r, "finch", Config{Sandbox: "rex", Image: "two.example.ts.net"})
	if _, err := r.srv.S.DB.Exec(`UPDATE runs SET state = 'cancelled' WHERE coworker = 'finch'`); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	want := []string{"one.example.ts.net", "two.example.ts.net"}
	if got := removalImages(removalIntents(t, r)); !slices.Equal(got, want) {
		t.Fatalf("intents for images %q, want %q", got, want)
	}
}

// Deleting with revisions that cannot be read would leave sandboxes running with no
// record, so the delete fails and keeps the rows.
func TestDeleteFailsWhenRevisionsCannotBeRead(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	useInventory(r, "rex")
	r.coworker("Finch", Config{Sandbox: "rex", Image: "one.example.ts.net"})
	revise(t, r, "finch", Config{Sandbox: "rex", Image: "two.example.ts.net"})
	for _, q := range []string{
		`ALTER TABLE revisions ALTER COLUMN config DROP NOT NULL`,
		`UPDATE revisions SET config = NULL WHERE coworker = 'finch' AND n = 1`,
	} {
		if _, err := r.srv.S.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if msg, err := r.srv.DeleteCoworker("finch", "test"); err == nil {
		t.Fatalf("deleted with an unreadable revision: %q", msg)
	}
	if !r.exists("finch") {
		t.Fatal("coworker rows were deleted")
	}
}

// A provider that finds a sandbox by name alone has one sandbox however many images the
// coworker's revisions name; machine and rex have one per image.
func TestOneRemovalPerSandbox(t *testing.T) {
	t.Parallel()
	for provider, want := range map[string][]string{
		"e2b":     {""},
		"daytona": {""},
		"nitro":   {""},
		"docker":  {""},
		"local":   {""},
		"rex":     {"one", "two"},
		"machine": {"one", "two"},
	} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			r := newServerRig(t, t.TempDir())
			useInventory(r, provider)
			r.coworker("Finch", Config{Sandbox: provider, Image: "one"})
			revise(t, r, "finch", Config{Sandbox: provider, Image: "two"})
			if _, err := r.srv.DeleteCoworker("finch", "test"); err != nil {
				t.Fatal(err)
			}
			if got := removalImages(removalIntents(t, r)); !slices.Equal(got, want) {
				t.Fatalf("intents for images %q, want %q", got, want)
			}
		})
	}
}

// The dashboard keeps a delete's message up longer when something is left over. Its
// pattern is checked in the built bundle, which is what ships.
func TestDashboardKeepsARetryingDeleteMessageUp(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	useInventory(r, "rex").setFailing(true)
	r.coworker("Finch", Config{Sandbox: "rex", Image: "mac.example.ts.net"})
	msg, err := r.srv.DeleteCoworker("finch", "test")
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("web/assets/coworker-*.js")
	if err != nil || len(files) != 1 {
		t.Fatalf("coworker bundle: %q %v", files, err)
	}
	js, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`/(Not removed\|[^/]*)/\.test\(`).FindSubmatch(js)
	if m == nil {
		t.Fatal("the bundle has no long-toast pattern")
	}
	if !regexp.MustCompile(string(m[1])).MatchString(msg) {
		t.Fatalf("pattern %q does not match %q", m[1], msg)
	}
}

// An imported external_name that no Remove may be given is left for a person to remove,
// rather than making the coworker impossible to delete.
func TestDeleteSkipsASandboxNameItCannotRemove(t *testing.T) {
	t.Parallel()
	for _, name := range []string{".", "a/b"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newServerRig(t, t.TempDir())
			prov := useInventory(r, "rex")
			prov.set("bystander", true)
			r.coworker("Finch", Config{Sandbox: "rex", Image: "mac.example.ts.net"})
			if _, err := r.srv.S.DB.Exec(`UPDATE coworkers SET external_name = ? WHERE id = 'finch'`, name); err != nil {
				t.Fatal(err)
			}
			msg, err := r.srv.DeleteCoworker("finch", "test")
			if err != nil {
				t.Fatalf("delete: %v", err)
			}
			want := fmt.Sprintf("Not removed: its rex sandbox %q", name)
			if r.exists("finch") || !strings.Contains(msg, want) {
				t.Fatalf("finch exists %v, message %q; want it deleted and %q", r.exists("finch"), msg, want)
			}
			if got := removalIntents(t, r); len(got) != 0 || prov.count() != 1 {
				t.Fatalf("intents %+v, %d sandboxes live; want no intent and no Remove", got, prov.count())
			}
		})
	}
}

// A revision whose config no longer parses (e.g. one an older Tahoma wrote) must not make
// the coworker impossible to delete: the delete goes ahead and names that sandbox as not
// removed.
func TestDeleteReportsARevisionWhoseConfigDoesNotParse(t *testing.T) {
	t.Parallel()
	r := newServerRig(t, t.TempDir())
	useInventory(r, "rex")
	r.coworker("Finch", Config{Sandbox: "rex", Image: "one.example.ts.net"})
	revise(t, r, "finch", Config{Sandbox: "rex", Image: "two.example.ts.net"})
	if _, err := r.srv.S.DB.Exec(`UPDATE revisions SET config = '{"sandbox": 5}' WHERE coworker = 'finch' AND n = 1`); err != nil {
		t.Fatal(err)
	}
	msg, err := r.srv.DeleteCoworker("finch", "test")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if want := "the sandbox of revision 1, whose config Tahoma cannot read"; r.exists("finch") || !strings.Contains(msg, want) {
		t.Fatalf("finch exists %v, message %q; want it deleted and %q", r.exists("finch"), msg, want)
	}
	if got, want := removalImages(removalIntents(t, r)), []string{"two.example.ts.net"}; !slices.Equal(got, want) {
		t.Fatalf("intents for images %q, want %q", got, want)
	}
}
