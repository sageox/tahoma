package tahoma

import "testing"

// A scheduled conversation's placeholder thread becomes the first post's thread once: a
// second post that also saw the placeholder doesn't take the conversation away from it.
func TestAdoptThreadOnlyOnce(t *testing.T) {
	t.Parallel()
	st := newStoreRig(t, t.TempDir())
	if _, err := st.CreateCoworker("Finch", "test", Config{Harness: "script", Sandbox: "local"}); err != nil {
		t.Fatal(err)
	}
	conv, err := st.NewConversation("finch", "C1", "local-1", "x")
	if err != nil {
		t.Fatal(err)
	}
	if thread, err := st.AdoptThread(conv.ID, "local-1", "111.1"); err != nil || thread != "111.1" {
		t.Fatalf("first adopt: %q %v", thread, err)
	}
	if thread, err := st.AdoptThread(conv.ID, "local-1", "222.2"); err != nil || thread != "111.1" {
		t.Fatalf("second adopt: %q %v, want the first post's thread", thread, err)
	}
	if c, _ := st.ConversationByID(conv.ID); c.Thread != "111.1" {
		t.Fatalf("thread %q", c.Thread)
	}
}
