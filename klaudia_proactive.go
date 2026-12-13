package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	gosync "sync"
	"time"

	"github.com/teceer/harness/internal/store"
)

// Klaudia speaks up by herself. Three things feed her:
//
//   - session events: a session finished its turn or waits for the user
//     (watch in serve.go); notices within announce_delay are said as one;
//   - messages from the orchestrator and agents (POST /api/klaudia/say),
//     phone call results and reminders;
//   - reminders she set with the remind tool, checked every 30 seconds.
//
// Where a message goes depends on whether the user is at the desk: there,
// Klaudia wakes and says it; away (the Mac client is not connected, the
// presence sensor says so, or a woken Klaudia was not heard for away_after
// minutes), it goes to the phone: a push, or a call when it is urgent.
// Session events are never escalated: watch already pushes those.

const klaudiaCaller = "Klaudia"

// --- presence and routing ---

// present reports whether the user is at the desk: the Home Assistant
// presence sensor when one is configured and readable, otherwise whether
// the Mac client is connected.
func (k *klaudiaManager) present() bool {
	if e := k.cfg.Klaudia.PresenceEntity; e != "" && k.presenceFn != nil {
		if on, err := k.presenceFn(e); err == nil {
			return on
		} else {
			log.Printf("klaudia: presence %s: %v", e, err)
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.subs) > 0 || k.client != nil
}

func (k *klaudiaManager) awake() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.conn != nil
}

// notify routes a message for the user: said at once when Klaudia is
// awake, said after waking her when the user is at the desk, otherwise
// pushed to the phone, or rung through when urgent. A woken Klaudia nobody
// listened to sends it to the phone after away_after minutes.
func (k *klaudiaManager) notify(msg string, urgent bool) {
	if k.awake() {
		k.deliver(msg)
		return
	}
	if !k.present() || k.quiet() {
		k.escalate(msg, urgent)
		return
	}
	k.deliver(msg)
	time.AfterFunc(time.Duration(k.cfg.Klaudia.AwayAfter)*time.Minute, func() {
		if k.unqueue(msg) {
			k.escalate(msg, urgent)
		}
	})
}

// unqueue takes msg back from the queue when it is still unheard.
func (k *klaudiaManager) unqueue(msg string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	for i, q := range k.queue {
		if q == msg {
			k.queue = append(k.queue[:i], k.queue[i+1:]...)
			return true
		}
	}
	return false
}

// escalate sends a message to the phone: a call when urgent (if the quiet
// hours and the hourly limit allow it), otherwise or failing that a push.
// When nothing reaches the phone it waits in the queue for the next wake.
func (k *klaudiaManager) escalate(msg string, urgent bool) {
	if urgent {
		h, err := k.call(huddleRequest{Topic: trim(stripTag(msg), 100),
			Brief: "Pilna wiadomość, której użytkownik nie usłyszał przy biurku:\n" + msg})
		if err == nil {
			log.Printf("klaudia: urgent message rung through (huddle %s)", short(h.ID))
			return
		}
		log.Printf("klaudia: urgent call: %v; sending a push", err)
	}
	if err := k.pushMsg(msg); err != nil {
		log.Printf("klaudia: push: %v; keeping it for the next wake", err)
		k.mu.Lock()
		k.queue = append(k.queue, msg)
		k.mu.Unlock()
	}
}

func (k *klaudiaManager) pushMsg(msg string) error {
	if k.pushFn == nil {
		return errors.New("no push")
	}
	title := "Klaudia"
	if tag := msgTag(msg); tag != "" {
		title += " · " + strings.ToLower(tag)
	}
	return k.pushFn(title, stripTag(msg))
}

var msgTagRe = regexp.MustCompile(`^\[([A-ZĄĆĘŁŃÓŚŹŻ]+)\]\s*`)

func msgTag(msg string) string {
	if m := msgTagRe.FindStringSubmatch(msg); m != nil {
		return m[1]
	}
	return ""
}

func stripTag(msg string) string { return msgTagRe.ReplaceAllString(msg, "") }

// --- session events ---

type sessionNotices struct {
	order []string          // session ids in the order they first spoke up
	text  map[string]string // the latest notice of each
	timer *time.Timer
}

// sessionEvent is called by watch when a session changes state. Finished
// turns and waits are collected for announce_delay and said together.
func (k *klaudiaManager) sessionEvent(se store.Session, prev string) {
	if !k.cfg.Klaudia.Announce() || se.Name == orchestratorName || strings.HasPrefix(se.ID, store.PendingPrefix) {
		return
	}
	var what string
	switch {
	case se.Status == store.Waiting:
		what = "czeka na użytkownika"
		if d := oneLine(se.Detail); d != "" {
			what += ": " + trim(d, 160)
		}
	case se.Status == store.Idle && prev == store.Working:
		what = "skończyła turę"
		if l := oneLine(firstLine(se.LastMessage)); l != "" {
			what += ": " + trim(l, 160)
		}
	default:
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	n := &k.notices
	if n.text == nil {
		n.text = map[string]string{}
	}
	if _, ok := n.text[se.ID]; !ok {
		n.order = append(n.order, se.ID)
	}
	n.text[se.ID] = sessionLabel(se) + " " + what
	if n.timer == nil {
		n.timer = time.AfterFunc(time.Duration(k.cfg.Klaudia.AnnounceDelay)*time.Second, k.flushNotices)
	}
}

// flushNotices says the collected session events as one [AGENT] message,
// unless it is quiet hours or the user is away (the phone got a push from
// watch already).
func (k *klaudiaManager) flushNotices() {
	k.mu.Lock()
	var parts []string
	for _, id := range k.notices.order {
		parts = append(parts, k.notices.text[id])
	}
	k.notices = sessionNotices{}
	k.mu.Unlock()
	if len(parts) == 0 {
		return
	}
	msg := "[AGENT] " + strings.Join(parts, "; ")
	switch {
	case inQuiet(k.cfg.Huddle.QuietHours, time.Now()):
		log.Printf("klaudia: quiet hours, not announcing: %s", trim(msg, 200))
	case !k.awake() && k.quiet():
		log.Printf("klaudia: do not disturb, not announcing: %s", trim(msg, 200))
	case !k.awake() && !k.present():
		log.Printf("klaudia: user away, not announcing: %s", trim(msg, 200))
	default:
		k.deliver(msg)
	}
}

// --- phone calls ---

// call rings the user's phone as Klaudia through the huddle manager (its
// quiet hours and hourly limit apply, except for a call back). Questions
// asked in the call go to the orchestrator; the outcome comes back to
// Klaudia as [TELEFON].
func (k *klaudiaManager) call(req huddleRequest) (*huddle, error) {
	if k.huddles == nil {
		return nil, errors.New("połączenia nie działają poza harness serve")
	}
	req.Brief = strings.TrimSpace(req.Brief)
	if req.Brief == "" {
		return nil, &httpErr{400, "brief is required"}
	}
	if strings.TrimSpace(req.Topic) == "" {
		req.Topic = trim(oneLine(firstLine(req.Brief)), 100)
	}
	req.Origin, req.Caller, req.SessionID = originAgent, klaudiaCaller, ""
	h, err := k.huddles.start(req)
	if err != nil {
		return nil, err
	}
	k.jr.add("call_phone", h.Topic, undoStep{Kind: "none"})
	go k.followCall(h)
	return h, nil
}

// followCall plays the calling agent's part: questions go to the
// orchestrator, the end goes back to Klaudia.
func (k *klaudiaManager) followCall(h *huddle) {
	asked := 0
	for {
		ev, ok := h.next(context.Background(), time.Minute)
		if !ok {
			continue
		}
		switch ev.Type {
		case "question":
			asked++
			go k.answerInCall(h, ev.Question)
		case "ended":
			k.callEnded(h, ev, asked)
			return
		}
	}
}

func (k *klaudiaManager) answerInCall(h *huddle, q string) {
	k.mu.Lock()
	k.asks++
	n := k.asks
	k.mu.Unlock()
	k.ask("Pytanie użytkownika z rozmowy telefonicznej z Klaudią (temat: "+h.Topic+"): "+q, n, func(reply string) {
		select {
		case <-h.done:
		default:
			select {
			case h.answers <- reply:
				return
			default:
			}
		}
		// The call is over: ring back when the user asked for it, otherwise
		// tell Klaudia.
		h.mu.Lock()
		cb := h.callback
		h.mu.Unlock()
		if cb != "" {
			if _, err := k.call(huddleRequest{Topic: "Oddzwaniam: " + trim(cb, 80), CallbackOf: h.ID,
				Brief: "Oddzwaniasz, bo użytkownik o to prosił (" + cb + "). Pytanie było: " + q + "\nOdpowiedź orkiestratora: " + reply}); err == nil {
				return
			}
		}
		k.notify("[TELEFON] Odpowiedź na pytanie z rozmowy („"+trim(q, 200)+"”): "+reply, false)
	})
}

func (k *klaudiaManager) callEnded(h *huddle, ev agentEvent, asked int) {
	var b strings.Builder
	switch ev.Status {
	case hMissed:
		b.WriteString("Użytkownik nie odebrał telefonu w sprawie: " + h.Topic + ".")
	case hDeclined:
		b.WriteString("Użytkownik odrzucił telefon w sprawie: " + h.Topic + ".")
	case hCancelled:
		b.WriteString("Połączenie w sprawie „" + h.Topic + "” nie doszło do skutku.")
	default:
		b.WriteString("Rozmowa telefoniczna w sprawie „" + h.Topic + "” zakończona.")
	}
	if len(ev.Decisions) > 0 {
		b.WriteString(" Ustalenia: " + numbered(ev.Decisions) + ".")
	}
	if ev.Callback != "" {
		fmt.Fprintf(&b, " Użytkownik czeka na telefon zwrotny: %s.", oneLine(ev.Callback))
		if asked == 0 || len(ev.Pending) == 0 {
			// Nothing is being worked on: hand the call back to the orchestrator.
			k.mu.Lock()
			k.asks++
			n := k.asks
			k.mu.Unlock()
			go k.ask("Użytkownik w rozmowie telefonicznej z Klaudią poprosił o telefon zwrotny: "+oneLine(ev.Callback)+
				". Ustal wynik, a potem zadzwoń: bin/klaudia call --callback "+h.ID+" \"<wynik>\".", n, func(r string) {
				k.notify("[ORKIESTRATOR] "+r, false)
			})
		}
	}
	if ev.TranscriptPath != "" {
		b.WriteString(" Transkrypt: " + ev.TranscriptPath + ".")
	}
	k.jr.add("call_ended", h.Topic+": "+ev.Status, undoStep{Kind: "none"})
	if ev.Status == hEnded && len(ev.Decisions) == 0 && ev.Callback == "" {
		return // talked it through, nothing left for the desk
	}
	if ev.Status == hMissed || ev.Status == hDeclined || ev.Status == hCancelled {
		k.deliver("[TELEFON] " + b.String()) // the phone did not work: the desk is all that is left
		return
	}
	k.notify("[TELEFON] "+b.String(), false)
}

// --- reminders ---

const (
	viaVoice = "voice"
	viaPhone = "phone"
	viaPush  = "push"
)

type reminder struct {
	ID      string    `json:"id"`
	At      time.Time `json:"at"`
	Text    string    `json:"text"`
	Via     string    `json:"via"`
	Created time.Time `json:"created"`
}

// reminders are kept in a small JSON file, rewritten on every change.
type reminders struct {
	path  string
	mu    gosync.Mutex
	items []reminder
}

func openReminders(path string) *reminders {
	r := &reminders{path: path}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &r.items)
	}
	return r
}

func (r *reminders) saveLocked() {
	b, _ := json.MarshalIndent(r.items, "", "  ")
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		os.Rename(tmp, r.path)
	} else {
		log.Printf("klaudia: reminders: %v", err)
	}
}

func (r *reminders) add(at time.Time, text, via string) reminder {
	r.mu.Lock()
	defer r.mu.Unlock()
	x := reminder{ID: short(newUUID()), At: at, Text: text, Via: via, Created: time.Now()}
	r.items = append(r.items, x)
	sort.SliceStable(r.items, func(i, j int) bool { return r.items[i].At.Before(r.items[j].At) })
	r.saveLocked()
	return x
}

func (r *reminders) remove(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, x := range r.items {
		if x.ID == id {
			r.items = append(r.items[:i], r.items[i+1:]...)
			r.saveLocked()
			return true
		}
	}
	return false
}

// due takes the reminders whose time has come.
func (r *reminders) due(now time.Time) []reminder {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out, keep []reminder
	for _, x := range r.items {
		if !x.At.After(now) {
			out = append(out, x)
		} else {
			keep = append(keep, x)
		}
	}
	if len(out) > 0 {
		r.items = keep
		r.saveLocked()
	}
	return out
}

func (r *reminders) list() []reminder {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]reminder(nil), r.items...)
}

// runReminders checks the reminders every 30 seconds.
func (k *klaudiaManager) runReminders(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		k.fireDue(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (k *klaudiaManager) fireDue(now time.Time) {
	for _, x := range k.rem.due(now) {
		k.fire(x)
	}
}

func (k *klaudiaManager) fire(x reminder) {
	log.Printf("klaudia: reminder %s (%s): %s", x.ID, x.Via, trim(x.Text, 120))
	msg := "[PRZYPOMNIENIE] " + x.Text
	switch x.Via {
	case viaPhone:
		if _, err := k.call(huddleRequest{Topic: "Przypomnienie: " + trim(x.Text, 90),
			Brief: "Dzwonisz z przypomnieniem, o które użytkownik prosił: " + x.Text + "\nPowiedz je krótko i zapytaj, czy coś z tym zrobić."}); err != nil {
			log.Printf("klaudia: reminder call: %v", err)
			k.notify(msg, false)
		}
	case viaPush:
		if err := k.pushMsg(msg); err != nil {
			k.notify(msg, false)
		}
	default:
		k.notify(msg, false)
	}
}

func parseVia(s string) string {
	switch f := fold(strings.TrimSpace(s)); {
	case strings.HasPrefix(f, "tel"), strings.HasPrefix(f, "zadzwon"), f == "phone", f == "call":
		return viaPhone
	case strings.HasPrefix(f, "push"), strings.HasPrefix(f, "powiadom"), strings.HasPrefix(f, "notyf"):
		return viaPush
	}
	return viaVoice
}

var (
	inRe    = regexp.MustCompile(`^za\s+(\d+(?:[.,]\d+)?|pol|jedna|jeden)?\s*(sek|s\b|min|m\b|godz|h\b|godzin|dzien|dni|doby)`)
	clockRe = regexp.MustCompile(`(\d{1,2})(?:[:.](\d{2}))?$`)
)

// parseWhen understands what the voice says about a time: „za 20 minut”,
// „za pół godziny”, „18:30”, „o 9”, „jutro 9:00”, „2026-12-14 09:00”,
// an RFC 3339 time or a Go duration („1h30m”). A bare clock time that has
// passed today means tomorrow.
func parseWhen(s string, now time.Time) (time.Time, error) {
	raw := strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02 15.04"} {
		if t, err := time.ParseInLocation(layout, raw, now.Location()); err == nil {
			return t, nil
		}
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return now.Add(d), nil
	}
	f := strings.TrimSpace(fold(raw))
	if f == "za godzine" {
		return now.Add(time.Hour), nil
	}
	if m := inRe.FindStringSubmatch(f); m != nil {
		n := 1.0
		switch m[1] {
		case "pol":
			n = 0.5
		case "", "jedna", "jeden":
		default:
			n, _ = strconv.ParseFloat(strings.Replace(m[1], ",", ".", 1), 64)
		}
		unit := map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'g': time.Hour, 'h': time.Hour, 'd': 24 * time.Hour}[m[2][0]]
		if n <= 0 {
			return time.Time{}, errors.New("podaj czas większy od zera")
		}
		return now.Add(time.Duration(n * float64(unit))), nil
	}
	day := now
	explicitDay := false
	switch {
	case strings.HasPrefix(f, "pojutrze"):
		day, explicitDay, f = now.AddDate(0, 0, 2), true, strings.TrimPrefix(f, "pojutrze")
	case strings.HasPrefix(f, "jutro"):
		day, explicitDay, f = now.AddDate(0, 0, 1), true, strings.TrimPrefix(f, "jutro")
	case strings.HasPrefix(f, "dzis"):
		explicitDay, f = true, strings.TrimPrefix(strings.TrimPrefix(f, "dzisiaj"), "dzis")
	}
	f = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(f), "o "))
	f = strings.TrimSpace(strings.TrimPrefix(f, "godz"))
	f = strings.TrimSpace(strings.TrimPrefix(f, "."))
	if m := clockRe.FindStringSubmatch(f); m != nil && m[0] == f {
		h, _ := strconv.Atoi(m[1])
		mm, _ := strconv.Atoi(cmp(m[2], "0"))
		if h > 23 || mm > 59 {
			return time.Time{}, fmt.Errorf("niepoprawna godzina „%s”", raw)
		}
		t := time.Date(day.Year(), day.Month(), day.Day(), h, mm, 0, 0, now.Location())
		if !t.After(now) && !explicitDay {
			t = t.AddDate(0, 0, 1)
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("nie rozumiem czasu „%s”: podaj np. „za 20 minut”, „18:30”, „jutro 9:00”", raw)
}

func whenPL(t, now time.Time) string {
	day := ""
	y1, m1, d1 := now.Date()
	y2, m2, d2 := t.Date()
	switch {
	case y1 == y2 && m1 == m2 && d1 == d2:
		day = "dziś"
	case now.AddDate(0, 0, 1).Format("2006-01-02") == t.Format("2006-01-02"):
		day = "jutro"
	default:
		day = t.Format("2006-01-02")
	}
	return day + " o " + t.Format("15:04")
}

var viaPL = map[string]string{viaVoice: "głosem", viaPhone: "telefonem", viaPush: "powiadomieniem"}

func (k *klaudiaManager) toolRemind(when, text, via string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return "O czym przypomnieć?"
	}
	now := time.Now()
	at, err := parseWhen(when, now)
	if err != nil {
		return err.Error()
	}
	if !at.After(now) {
		return "Ten czas już minął."
	}
	v := parseVia(via)
	x := k.rem.add(at, trim(text, 500), v)
	k.jr.add("remind", whenPL(at, now)+" ("+viaPL[v]+"): "+trim(text, 160), undoStep{Kind: "reminder", Reminder: x.ID})
	return "Przypomnę " + whenPL(at, now) + " " + viaPL[v] + "."
}

func (k *klaudiaManager) toolReminders() string {
	items := k.rem.list()
	if len(items) == 0 {
		return "Nie ma żadnych przypomnień."
	}
	now := time.Now()
	var b strings.Builder
	var card []string
	for _, x := range items {
		fmt.Fprintf(&b, "- %s %s: %s\n", whenPL(x.At, now), viaPL[x.Via], x.Text)
		if len(card) < 12 {
			card = append(card, x.At.Format("15:04")+" | "+trim(x.Text, 40))
		}
	}
	k.show(map[string]any{"title": "Przypomnienia", "lines": card})
	return b.String()
}
