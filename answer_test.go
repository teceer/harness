package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teceer/harness/internal/store"
)

const questionScreen = `
  Ask · Wdrożenie

  Wdrożyć teraz?
  ❯ 1. Tak, wdróż
       na produkcję
    2. Nie, poczekaj
       do jutra
    3. Type something else

  ↑/↓ to navigate · enter to select · esc to cancel
`

const permissionScreen = `
 Bash command
   rm -rf build
 Do you want to proceed?
 ❯ 1. Yes
   2. Yes, and don't ask again
   3. No
`

// waitingServer has sess-1 waiting on prompt; keys collects what reaches it.
func waitingServer(t *testing.T, prompt store.Prompt, screen *string) (srv *webServer, keys *[]string) {
	t.Helper()
	srv, _ = testServer(t)
	keys = &[]string{}
	srv.captureFn = func(string) (string, error) { return *screen, nil }
	srv.pressFn = func(_, key string) error { *keys = append(*keys, key); return nil }
	setPrompt(t, srv, prompt)
	return srv, keys
}

func setPrompt(t *testing.T, srv *webServer, p store.Prompt) store.Session {
	t.Helper()
	var se store.Session
	if err := srv.st.Tx(func(tx *store.Tx) error {
		var err error
		if se, _, err = tx.Get("sess-1"); err != nil {
			return err
		}
		se.Status, se.TmuxPane, se.Detail, se.Prompt = store.Waiting, "%1", "Claude needs your permission", p
		return tx.Put(se)
	}); err != nil {
		t.Fatal(err)
	}
	return se
}

var deployQuestion = store.Prompt{ID: "toolu_1", Tool: true, Text: "Wdrożyć teraz?",
	Options: []string{"Tak, wdróż", "Nie, poczekaj"}}

func TestPushListsKnownAnswers(t *testing.T) {
	screen := questionScreen
	srv, _ := waitingServer(t, deployQuestion, &screen)
	srv.pushStore().add("ExponentPushToken[new]", "iPhone", true)
	srv.pushStore().add("ExponentPushToken[old]", "iPhone", false)
	var got []expoMessage
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{"data":[{"status":"ok"},{"status":"ok"}]}`))
	}))
	defer fake.Close()
	old := expoPushURL
	expoPushURL = fake.URL
	defer func() { expoPushURL = old }()
	push := func(p store.Prompt) map[string]expoMessage {
		t.Helper()
		se, body := srv.promptPush(setPrompt(t, srv, p))
		srv.sendPush(se, "x", body)
		out := map[string]expoMessage{}
		for _, m := range got {
			out[m.To] = m
		}
		if len(out) != 2 {
			t.Fatalf("sent %d messages, want 2", len(out))
		}
		return out
	}

	m := push(deployQuestion)
	for _, x := range m {
		if x.Body != "Wdrożyć teraz?\n1. Tak, wdróż\n2. Nie, poczekaj" || x.Data["prompt"] != "toolu_1" {
			t.Errorf("message %+v", x)
		}
	}
	if c := m["ExponentPushToken[new]"].CategoryID; c != "answers-2" {
		t.Errorf("category %q", c)
	}
	// An app that never registered "answers-2" would show no buttons at all.
	if c := m["ExponentPushToken[old]"].CategoryID; c != "waiting" {
		t.Errorf("category for an older app %q", c)
	}

	// No known answers, or another dialog on top: as before.
	screen = permissionScreen
	for _, p := range []store.Prompt{{ID: "n-1"}, deployQuestion} {
		x := push(p)["ExponentPushToken[new]"]
		if x.CategoryID != "waiting" || x.Body != "Claude needs your permission" {
			t.Errorf("prompt %s: %+v", p.ID, x)
		}
	}
}

func TestPromptBodyKeepsAnswers(t *testing.T) {
	long := strings.Repeat("ż", 80)
	body := promptBody(store.Session{Prompt: store.Prompt{Text: strings.Repeat("pytanie ", 90),
		Options: []string{long, long, "Nie"}}})
	if n := len([]rune(body)); n > maxBody || trim(body, maxBody) != body {
		t.Errorf("body has %d runes", n)
	}
	if !strings.HasSuffix(body, "\n3. Nie") || !strings.Contains(body, "\n1. żż") {
		t.Errorf("body %q", body)
	}
}

func TestAnswerReachesOnlyItsPrompt(t *testing.T) {
	next := store.Prompt{ID: "toolu_2", Tool: true, Text: "Usunąć?", Options: []string{"Tak", "Nie"}}
	for _, tc := range []struct {
		name   string
		pushed store.Prompt
		before string // screen when the push went out
		now    store.Prompt
		screen string
		ok     bool
	}{
		{"same question", deployQuestion, questionScreen, deployQuestion, questionScreen, true},
		{"cursor moved", deployQuestion, questionScreen, deployQuestion,
			strings.NewReplacer("❯ 1.", "  1.", "  2.", "❯ 2.").Replace(questionScreen), true},
		{"next question", deployQuestion, questionScreen, next, "❯ 1. Tak\n  2. Nie\n", false},
		{"answered at the desk", deployQuestion, questionScreen, store.Prompt{}, "❯ ", false},
		{"dismissed, no hook seen", deployQuestion, questionScreen, deployQuestion, "❯ ", false},
		{"a permission on top", deployQuestion, questionScreen, deployQuestion, permissionScreen, false},
		{"same permission", store.Prompt{ID: "n-1"}, permissionScreen, store.Prompt{ID: "n-1"}, permissionScreen, true},
		{"next permission", store.Prompt{ID: "n-1"}, permissionScreen, store.Prompt{ID: "n-2"}, permissionScreen, false},
		{"approved, tool still running", store.Prompt{ID: "n-1"}, permissionScreen, store.Prompt{ID: "n-1"}, "Running…", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			screen := tc.before
			srv, keys := waitingServer(t, tc.pushed, &screen)
			se, _ := srv.st.Find("sess-1")
			srv.promptPush(se)
			setPrompt(t, srv, tc.now)
			screen = tc.screen
			err := srv.answerPrompt("sess-1", tc.pushed.ID, "1")
			if tc.ok && (err != nil || len(*keys) != 1) {
				t.Fatalf("err %v, keys %v", err, *keys)
			}
			if !tc.ok && (!errors.Is(err, errPromptGone) || len(*keys) != 0) {
				t.Fatalf("err %v, keys %v", err, *keys)
			}
		})
	}
}

func TestAnswerOnce(t *testing.T) {
	screen := questionScreen
	srv, keys := waitingServer(t, deployQuestion, &screen)
	// No push from this process: serve restarted in between.
	if err := srv.answerPrompt("sess-1", "toolu_1", "2"); err != nil {
		t.Fatal(err)
	}
	if err := srv.answerPrompt("sess-1", "toolu_1", "1"); !errors.Is(err, errPromptGone) {
		t.Errorf("second answer: %v", err)
	}
	if len(*keys) != 1 || (*keys)[0] != "2" {
		t.Errorf("keys %v", *keys)
	}
}
