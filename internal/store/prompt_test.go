package store

import (
	"path/filepath"
	"testing"
)

func TestPromptKeepsSchemaVersion(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	put := func(s Session) {
		t.Helper()
		if err := st.Tx(func(tx *Tx) error { return tx.Put(s) }); err != nil {
			t.Fatal(err)
		}
	}
	s := Session{ID: "s1", Status: Waiting, Prompt: Prompt{ID: "t1", Options: []string{"Tak", "Nie"}}}
	put(s)
	if got, _ := st.Find("s1"); got.Prompt.ID != "t1" || len(got.Prompt.Options) != 2 {
		t.Errorf("prompt %+v", got.Prompt)
	}
	s.Prompt = Prompt{}
	put(s)
	if got, _ := st.Find("s1"); got.Prompt.ID != "" {
		t.Errorf("prompt not cleared: %+v", got.Prompt)
	}
	// Binaries before the prompts table refuse anything above 3.
	var v int
	st.db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != 3 {
		t.Errorf("user_version %d, want 3", v)
	}
}
