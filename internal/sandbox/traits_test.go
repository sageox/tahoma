package sandbox

import "testing"

func TestEveryProviderHasTraits(t *testing.T) {
	names := append(Names(), "machine")
	for _, name := range names {
		tr, ok := TraitsOf(name)
		if !ok {
			t.Fatalf("TraitsOf(%q) missing", name)
		}
		if tr.BaseURL == nil {
			t.Fatalf("TraitsOf(%q).BaseURL is nil", name)
		}
	}
	if tr, ok := TraitsOf(""); !ok || !tr.HostLocal {
		t.Fatalf("TraitsOf(\"\") = %+v, %v; want local alias", tr, ok)
	}
	sharedUser := map[string]bool{"machine": true, "rex": true}
	imageLocates := map[string]bool{"machine": true, "rex": true}
	for _, name := range append(names, "") {
		tr, _ := TraitsOf(name)
		if got, want := tr.ImageLocates, imageLocates[name]; got != want {
			t.Errorf("TraitsOf(%q).ImageLocates = %v, want %v", name, got, want)
		}
		if got, want := tr.SharedUser, sharedUser[name]; got != want {
			t.Errorf("TraitsOf(%q).SharedUser = %v, want %v", name, got, want)
		}
	}
}
