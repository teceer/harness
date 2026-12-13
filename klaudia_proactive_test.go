package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/teceer/harness/internal/store"
)

// testKlaudia is a Klaudia with a fake phone: pushes and rings are only
// recorded, nothing reaches a real device.
type phoneLog struct {
	mu     gosync.Mutex
	pushes []string
}

func (p *phoneLog) all() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.pushes...)
}

func testKlaudia(t *testing.T) (*webServer, *klaudiaManager, *phoneLog, *[]string) {
	srv, _, k, pl, rang := klaudiaServer(t)
	return srv, k, pl, rang
}

func klaudiaServer(t *testing.T) (*webServer, *httptest.Server, *klaudiaManager, *phoneLog, *[]string) {
	t.Helper()
	srv, _, _, rang := huddleServer(t)
	k := newKlaudiaManager(srv.cfg, srv.st)
	t.Cleanup(k.jr.close) // before the temp dir goes
	k.huddles = srv.huddles
	k.presenceFn = nil
	pl := &phoneLog{}
	k.pushFn = func(title, body string) error {
		pl.mu.Lock()
		pl.pushes = append(pl.pushes, title+": "+body)
		pl.mu.Unlock()
		return nil
	}
	srv.klaudia = k
	mux := http.NewServeMux()
	srv.routes(mux) // the klaudia routes exist only with a klaudia
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return srv, ts, k, pl, rang
}

func (k *klaudiaManager) queued() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.queue...)
}

// atDesk makes the Mac client look connected (an /api/klaudia/events subscriber).
func atDesk(k *klaudiaManager) chan map[string]any {
	ch := make(chan map[string]any, 16)
	k.mu.Lock()
	k.subs[ch] = struct{}{}
	k.mu.Unlock()
	return ch
}

func TestParseWhen(t *testing.T) {
	now := time.Date(2026, 12, 13, 17, 40, 0, 0, time.Local)
	cases := map[string]time.Time{
		"za 20 minut":      now.Add(20 * time.Minute),
		"za pół godziny":   now.Add(30 * time.Minute),
		"za godzinę":       now.Add(time.Hour),
		"za 2 godziny":     now.Add(2 * time.Hour),
		"za 1,5 h":         now.Add(90 * time.Minute),
		"1h30m":            now.Add(90 * time.Minute),
		"18:30":            time.Date(2026, 12, 13, 18, 30, 0, 0, time.Local),
		"o 9":              time.Date(2026, 12, 14, 9, 0, 0, 0, time.Local), // passed today: tomorrow
		"jutro 9:00":       time.Date(2026, 12, 14, 9, 0, 0, 0, time.Local),
		"jutro o 7.15":     time.Date(2026, 12, 14, 7, 15, 0, 0, time.Local),
		"2026-12-20 08:05": time.Date(2026, 12, 20, 8, 5, 0, 0, time.Local),
	}
	for in, want := range cases {
		got, err := parseWhen(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("parseWhen(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "kiedyś", "25:00", "za 0 minut"} {
		if _, err := parseWhen(bad, now); err == nil {
			t.Errorf("parseWhen(%q) should fail", bad)
		}
	}
}

func TestParseVia(t *testing.T) {
	for in, want := range map[string]string{"": viaVoice, "głos": viaVoice, "telefon": viaPhone, "zadzwoń": viaPhone, "push": viaPush, "powiadomienie": viaPush} {
		if got := parseVia(in); got != want {
			t.Errorf("parseVia(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestSessionEventsAreDebouncedIntoOneNotice(t *testing.T) {
	_, k, pl, _ := testKlaudia(t)
	k.cfg.Klaudia.AnnounceDelay = 3600 // flushed by hand below
	k.cfg.Huddle.QuietHours = ""
	events := atDesk(k)

	a := store.Session{ID: "a1", Name: "monitory", Cwd: "/x/monitory", Status: store.Working}
	k.sessionEvent(store.Session{ID: "a1", Name: "monitory", Cwd: "/x/monitory", Status: store.Waiting, Detail: "Zgoda na push?"}, store.Working)
	a.Status, a.LastMessage = store.Idle, "Gotowe, testy przechodzą.\nszczegóły"
	k.sessionEvent(a, store.Working) // replaces the earlier notice of the same session
	k.sessionEvent(store.Session{ID: "b2", Name: "core11", Cwd: "/x/core11", Status: store.Waiting}, store.Working)
	k.sessionEvent(store.Session{ID: "o", Name: orchestratorName, Cwd: "/x/k", Status: store.Waiting}, store.Working)
	k.sessionEvent(store.Session{ID: "c3", Name: "x", Status: store.Working}, store.Idle) // not announced

	k.flushNotices()
	q := k.queued()
	if len(q) != 1 {
		t.Fatalf("want one combined notice, got %q", q)
	}
	if !strings.HasPrefix(q[0], "[AGENT] monitory (monitory) skończyła turę: Gotowe, testy przechodzą.; core11 (core11) czeka") ||
		strings.Contains(q[0], "Zgoda") || strings.Contains(q[0], orchestratorName) || strings.Contains(q[0], "szczegóły") {
		t.Fatalf("notice: %q", q[0])
	}
	select {
	case ev := <-events:
		if ev["type"] != "wake" {
			t.Fatalf("event %v", ev)
		}
	default:
		t.Fatal("Klaudia was not woken")
	}
	if len(pl.all()) != 0 {
		t.Fatalf("session events must not be pushed by Klaudia (watch does): %v", pl.all())
	}
}

func TestSessionEventsRespectQuietHoursAbsenceAndConfig(t *testing.T) {
	_, k, _, _ := testKlaudia(t)
	k.cfg.Klaudia.AnnounceDelay = 3600
	ev := store.Session{ID: "a1", Name: "monitory", Status: store.Waiting}

	k.sessionEvent(ev, store.Working) // nobody at the desk
	k.flushNotices()
	atDesk(k)
	k.cfg.Huddle.QuietHours = "00:00-23:59"
	k.sessionEvent(ev, store.Working)
	k.flushNotices()
	k.cfg.Huddle.QuietHours = ""
	off := false
	k.cfg.Klaudia.AnnounceAgents = &off
	k.sessionEvent(ev, store.Working)
	k.flushNotices()
	if q := k.queued(); len(q) != 0 {
		t.Fatalf("announced anyway: %q", q)
	}
}

func TestPresenceSensorWins(t *testing.T) {
	_, k, _, _ := testKlaudia(t)
	atDesk(k)
	k.cfg.Klaudia.PresenceEntity = "binary_sensor.biurko"
	k.presenceFn = func(string) (bool, error) { return false, nil }
	if k.present() {
		t.Fatal("sensor says away")
	}
	k.presenceFn = func(string) (bool, error) { return false, errors.New("HA down") }
	if !k.present() {
		t.Fatal("unreadable sensor: fall back to the connected client")
	}
}

func TestNotifyRoutesByPresence(t *testing.T) {
	_, k, pl, rang := testKlaudia(t)
	k.cfg.Huddle.QuietHours = ""

	// Away: a push, no call.
	k.notify("[ORKIESTRATOR] Raport gotowy.", false)
	if p := pl.all(); len(p) != 1 || p[0] != "Klaudia · orkiestrator: Raport gotowy." {
		t.Fatalf("pushes %q", p)
	}
	// Away and urgent: the phone rings.
	k.notify("[ORKIESTRATOR] Produkcja leży.", true)
	if len(*rang) != 1 || len(pl.all()) != 1 {
		t.Fatalf("urgent: rang %v, pushes %v", *rang, pl.all())
	}
	// Urgent but quiet hours: the call is refused, a push goes instead.
	k.huddles.finish(k.huddles.active, hEnded, "test")
	k.cfg.Huddle.QuietHours = "00:00-23:59"
	k.notify("[ORKIESTRATOR] Znowu leży.", true)
	if len(*rang) != 1 || len(pl.all()) != 2 {
		t.Fatalf("quiet: rang %v, pushes %v", *rang, pl.all())
	}

	// At the desk: Klaudia is woken, and an unheard message escalates.
	atDesk(k)
	k.notify("[ORKIESTRATOR] Wynik.", false)
	if q := k.queued(); len(q) != 1 || len(pl.all()) != 2 {
		t.Fatalf("at desk: queue %q, pushes %v", q, pl.all())
	}
	if !k.unqueue("[ORKIESTRATOR] Wynik.") {
		t.Fatal("unqueue")
	}
	k.escalate("[ORKIESTRATOR] Wynik.", false)
	if len(pl.all()) != 3 {
		t.Fatal("unheard message not pushed")
	}
	// Without any phone the message waits for the next wake.
	k.pushFn = func(string, string) error { return errNoDevices }
	k.escalate("[ORKIESTRATOR] Bez telefonu.", false)
	if q := k.queued(); len(q) != 1 || q[0] != "[ORKIESTRATOR] Bez telefonu." {
		t.Fatalf("queue %q", q)
	}
}

func TestRemindersFireUndoAndPersist(t *testing.T) {
	_, k, pl, rang := testKlaudia(t)
	k.cfg.Huddle.QuietHours = ""
	if got := k.toolRemind("za 10 minut", "wyjąć pranie", "głos"); !strings.HasPrefix(got, "Przypomnę dziś o") && !strings.HasPrefix(got, "Przypomnę jutro o") {
		t.Fatal(got)
	}
	k.toolRemind("za 20 minut", "spotkanie z Michałem", "telefon")
	k.toolRemind("za 30 minut", "zamówić kuriera", "push")
	if got := k.toolRemind("wczoraj", "x", ""); !strings.Contains(got, "nie rozumiem") {
		t.Fatal(got)
	}

	// Kept on disk.
	if re := openReminders(filepath.Join(k.cfg.Home, "klaudia-reminders.json")); len(re.list()) != 3 {
		t.Fatalf("persisted %d", len(re.list()))
	}
	// Undo takes the last one away.
	if got := k.undo(1); !strings.Contains(got, "kuriera") {
		t.Fatal(got)
	}
	if n := len(k.rem.list()); n != 2 {
		t.Fatalf("after undo %d", n)
	}

	k.fireDue(time.Now().Add(15 * time.Minute)) // voice, nobody at the desk: push
	if p := pl.all(); len(p) != 1 || !strings.Contains(p[0], "wyjąć pranie") {
		t.Fatalf("pushes %q", p)
	}
	k.fireDue(time.Now().Add(25 * time.Minute)) // phone
	if len(*rang) != 1 {
		t.Fatalf("rang %v", *rang)
	}
	if n := len(k.rem.list()); n != 0 {
		t.Fatalf("left %d", n)
	}
	// A fired reminder cannot be undone.
	if got := k.undo(1); strings.Contains(got, "Cofnięte: spotkanie") {
		t.Fatal(got)
	}
}

func TestKlaudiaCallEndpointAndOutcome(t *testing.T) {
	srv, ts, k, _, rang := klaudiaServer(t)
	srv.cfg.Huddle.QuietHours = ""
	atDesk(k)

	var e map[string]string
	if code := apiJSON(t, ts, "POST", "/api/klaudia/call", huddleRequest{}, &e); code != http.StatusBadRequest {
		t.Fatalf("no brief = %d %v", code, e)
	}
	var h map[string]any
	if code := apiJSON(t, ts, "POST", "/api/klaudia/call", huddleRequest{Brief: "Wdrożenie gotowe.\nCzy puszczamy?", Questions: []string{"Puścić dziś?"}}, &h); code != http.StatusCreated {
		t.Fatalf("call = %d %v", code, h)
	}
	if h["caller"] != klaudiaCaller || h["topic"] != "Wdrożenie gotowe." || len(*rang) != 1 {
		t.Fatalf("call %v, rang %v", h, *rang)
	}
	hd := srv.huddles.get(h["id"].(string))
	if p := srv.huddles.systemPrompt(hd); !strings.Contains(p, "Jesteś Klaudią") || !strings.Contains(p, "Puścić dziś?") {
		t.Fatalf("prompt: %s", p)
	}
	// Only one call at a time, and quiet hours hold.
	if code := apiJSON(t, ts, "POST", "/api/klaudia/call", huddleRequest{Brief: "b"}, &e); code != http.StatusConflict {
		t.Fatalf("second call = %d", code)
	}

	hd.mu.Lock()
	hd.decisions = []string{"Wdrażamy jutro o 9."}
	hd.mu.Unlock()
	srv.huddles.finish(hd, hEnded, "user")
	waitFor(t, "the outcome as [TELEFON]", func() bool {
		q := k.queued()
		return len(q) == 1 && strings.HasPrefix(q[0], "[TELEFON]") && strings.Contains(q[0], "Wdrażamy jutro o 9.")
	})

	srv.cfg.Huddle.QuietHours = "00:00-23:59"
	if code := apiJSON(t, ts, "POST", "/api/klaudia/call", huddleRequest{Brief: "b"}, &e); code != http.StatusTooManyRequests {
		t.Fatalf("quiet = %d %v", code, e)
	}
	var j []journalEntry
	apiJSON(t, ts, "GET", "/api/klaudia/journal", nil, &j)
	actions := ""
	for _, x := range j {
		actions += x.Action + " "
	}
	if !strings.Contains(actions, "call_phone") || !strings.Contains(actions, "call_ended") {
		t.Fatalf("journal: %s", actions)
	}
}

func TestMissedCallIsSaidAtTheDesk(t *testing.T) {
	srv, k, pl, _ := testKlaudia(t)
	srv.cfg.Huddle.QuietHours = ""
	h, err := k.call(huddleRequest{Brief: "Przypomnienie: lek."})
	if err != nil {
		t.Fatal(err)
	}
	srv.huddles.finish(h, hMissed, "no answer")
	waitFor(t, "missed call queued", func() bool {
		q := k.queued()
		return len(q) == 1 && strings.Contains(q[0], "nie odebrał")
	})
	if len(pl.all()) != 0 {
		t.Fatal("a missed call is not pushed")
	}
}

func TestToolsDescribeWhenToCall(t *testing.T) {
	k := &klaudiaManager{}
	names := map[string]string{}
	for _, tl := range k.tools() {
		names[tl.Name] = tl.Description
	}
	for _, n := range []string{"call_phone", "remind", "reminders"} {
		if names[n] == "" {
			t.Fatalf("missing tool %s", n)
		}
	}
	if !strings.Contains(names["call_phone"], "Przy biurku nigdy nie dzwoń") || !strings.Contains(k.systemPrompt(), "przy biurku zawsze mówisz") {
		t.Fatal("call vs voice rule missing")
	}
}

func TestDoNotDisturbKeepsTheDeskQuiet(t *testing.T) {
	_, ts, k, pl, _ := klaudiaServer(t)
	k.cfg.Huddle.QuietHours = ""
	events := atDesk(k)

	post := func(body string) bool {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/klaudia/dnd", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret-token")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var got struct{ On bool }
		json.NewDecoder(res.Body).Decode(&got)
		return got.On
	}
	if !post(`{"on": true}`) {
		t.Fatal("do not disturb not on")
	}
	// At the desk, but quiet: the message goes to the phone, nothing wakes the Mac.
	k.notify("[ORKIESTRATOR] Raport gotowy.", false)
	if p := pl.all(); len(p) != 1 {
		t.Fatalf("pushes %q", p)
	}
	k.deliver("[TELEFON] Nie odebrałeś.")
	for len(events) > 0 {
		if e := <-events; e["type"] == "wake" {
			t.Fatalf("woken in do not disturb: %v", e)
		}
	}
	if q := k.queued(); len(q) != 1 {
		t.Fatalf("queue %q", q)
	}
	// It survives a restart.
	k2 := newKlaudiaManager(k.cfg, k.st)
	t.Cleanup(k2.jr.close)
	if !k2.quiet() {
		t.Fatal("do not disturb lost on restart")
	}
	if post(`{"on": false}`) || k.quiet() {
		t.Fatal("do not disturb not off")
	}
}
