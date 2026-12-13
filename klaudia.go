package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	gosync "sync"
	"time"

	"github.com/coder/websocket"
	"github.com/teceer/harness/internal/config"
	"github.com/teceer/harness/internal/store"
	"github.com/teceer/harness/internal/tmux"
	"github.com/teceer/harness/internal/transcript"
)

// Klaudia is the voice assistant on the desk. The Mac client (a hotkey
// opens the microphone) connects to /api/klaudia/live with the same audio
// protocol as the phone in a huddle: PCM16 16 kHz in, PCM16 24 kHz out,
// JSON control messages. The voice is Gemini Live; it oversees the harness
// sessions, hands bigger work to a Claude orchestrator session, drives Home
// Assistant and shows cards on the OLED. Every action goes to a journal
// with its inverse, so "cofnij" can take it back.
//
// The conversation outlives a connection: the resumption handle is kept,
// so waking Klaudia again continues where it stopped.

const orchestratorName = "klaudia-orkiestrator"

type klaudiaManager struct {
	dnd bool // do not disturb (under mu)
	cfg *config.Config
	st  *store.Store
	ha  *haClient
	jr  *journal

	dial func(ctx context.Context, system string, tools []liveTool, handle string) (liveConn, error)

	mu        gosync.Mutex
	client    *websocket.Conn
	clientGen int
	conn      liveConn
	stop      context.CancelFunc
	handle    string
	handleAt  time.Time
	playUntil time.Time
	queue     []string // [ORKIESTRATOR]/[AGENT] messages waiting for the next wake
	asks      int
	lines     []huddleLine
	// subscribers of /api/klaudia/events (the Mac client): wake, show
	subs    map[chan map[string]any]struct{}
	notices sessionNotices // session events waiting to be said together

	rem     *reminders
	huddles *huddleManager // calls to the phone; nil outside serve
	// pushFn sends a notification to the phone (nil: no push);
	// presenceFn reads the presence sensor (tests replace both).
	pushFn     func(title, body string) error
	presenceFn func(entity string) (bool, error)
}

func newKlaudiaManager(cfg *config.Config, st *store.Store) *klaudiaManager {
	k := &klaudiaManager{cfg: cfg, st: st, subs: map[chan map[string]any]struct{}{}}
	k.ha = newHAClient(cfg.Klaudia)
	k.jr = openJournal(filepath.Join(cfg.Home, "klaudia-journal.jsonl"))
	k.rem = openReminders(filepath.Join(cfg.Home, "klaudia-reminders.json"))
	k.presenceFn = k.ha.isOn
	k.loadDND()
	hc := cfg.Huddle
	hc.Voice = cfg.Klaudia.Voice
	k.dial = func(ctx context.Context, system string, tools []liveTool, handle string) (liveConn, error) {
		c, err := dialLive(ctx, hc, system, tools, handle)
		if err != nil {
			return nil, err
		}
		return c, nil
	}
	return k
}

func (s *webServer) klaudiaRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/klaudia/live", s.auth(s.klaudiaLive))
	mux.Handle("GET /api/klaudia/events", s.auth(s.klaudiaEvents))
	mux.Handle("POST /api/klaudia/say", s.auth(s.klaudiaSay))
	mux.Handle("POST /api/klaudia/show", s.auth(s.klaudiaShow))
	mux.Handle("GET /api/klaudia/dnd", s.auth(s.klaudiaDND))
	mux.Handle("POST /api/klaudia/dnd", s.auth(s.klaudiaDND))
	mux.Handle("GET /api/klaudia/journal", s.auth(s.klaudiaJournal))
	mux.Handle("POST /api/klaudia/call", s.auth(s.klaudiaCall))
	mux.Handle("GET /api/klaudia/reminders", s.auth(s.klaudiaReminders))
}

func (s *webServer) klaudiaLive(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	c.SetReadLimit(1 << 20)
	aec := r.URL.Query().Get("aec") != "0"
	s.logAction(r, "klaudia: client connected (echo cancellation %v)", aec)
	s.klaudia.serveClient(c, aec)
}

// klaudiaEvents is a server-sent event stream for the Mac client: "wake"
// asks it to open the microphone (the orchestrator has an answer), "show"
// carries a card for the screen.
func (s *webServer) klaudiaEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	ch := make(chan map[string]any, 16)
	k := s.klaudia
	k.mu.Lock()
	k.subs[ch] = struct{}{}
	k.mu.Unlock()
	defer func() {
		k.mu.Lock()
		delete(k.subs, ch)
		k.mu.Unlock()
	}()
	fmt.Fprint(w, ": ok\n\n")
	fl.Flush()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
		case ev := <-ch:
			b, _ := json.Marshal(ev)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		fl.Flush()
	}
}

// klaudiaSay lets the orchestrator (or any agent) speak through Klaudia;
// when she is asleep the client is woken, and when the user is away the
// message goes to the phone (a call when urgent).
func (s *webServer) klaudiaSay(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text   string `json:"text"`
		From   string `json:"from"`
		Urgent bool   `json:"urgent"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body) != nil || strings.TrimSpace(body.Text) == "" {
		jsonError(w, http.StatusBadRequest, "text required")
		return
	}
	from := strings.ToUpper(cmp(strings.TrimSpace(body.From), "orkiestrator"))
	s.klaudia.notify(fmt.Sprintf("[%s] %s", from, trim(body.Text, 3000)), body.Urgent)
	writeJSON(w, map[string]string{"ok": "1"})
}

// klaudiaCall rings the phone as Klaudia (bin/klaudia call): quiet hours
// and the hourly limit apply unless callbackOf names a call in which the
// user asked to be called back.
func (s *webServer) klaudiaCall(w http.ResponseWriter, r *http.Request) {
	var req huddleRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	h, err := s.klaudia.call(req)
	if err != nil {
		var he *httpErr
		if errors.As(err, &he) {
			jsonError(w, he.code, he.msg)
		} else {
			jsonError(w, http.StatusServiceUnavailable, err.Error())
		}
		return
	}
	s.logAction(r, "klaudia: call %s: %s", short(h.ID), h.Topic)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(h.view())
}

func (s *webServer) klaudiaReminders(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.klaudia.rem.list())
}

func (s *webServer) klaudiaShow(w http.ResponseWriter, r *http.Request) {
	var card map[string]any
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<18)).Decode(&card) != nil {
		jsonError(w, http.StatusBadRequest, "card json required")
		return
	}
	s.klaudia.show(card)
	writeJSON(w, map[string]string{"ok": "1"})
}

func (s *webServer) klaudiaJournal(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.klaudia.jr.recent(30))
}

func (k *klaudiaManager) broadcast(ev map[string]any) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for ch := range k.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (k *klaudiaManager) toClient(v any) {
	k.mu.Lock()
	c := k.client
	k.mu.Unlock()
	if c != nil {
		writeJSONWS(context.Background(), c, v)
	}
}

// show sends a card to the screen: through the live connection when there
// is one, otherwise through the event stream.
func (k *klaudiaManager) show(card map[string]any) {
	ev := map[string]any{"type": "show", "card": card}
	k.mu.Lock()
	live := k.client != nil
	k.mu.Unlock()
	if live {
		k.toClient(ev)
	} else {
		k.broadcast(ev)
	}
}

// deliver gives the voice a message from the orchestrator or an agent: at
// once when Klaudia is awake, otherwise queued and the client woken.
func (k *klaudiaManager) deliver(msg string) {
	k.mu.Lock()
	conn := k.conn
	if conn == nil {
		k.queue = append(k.queue, msg)
	}
	k.mu.Unlock()
	k.addLine("agent", msg)
	if conn != nil {
		k.say(msg + " (Przekaż to użytkownikowi własnymi słowami, krótko.)")
		return
	}
	if k.quiet() {
		return // do not disturb: it waits for the next time she is woken by hand
	}
	k.broadcast(map[string]any{"type": "wake", "reason": trim(msg, 200)})
}

func (k *klaudiaManager) addLine(role, text string) {
	k.mu.Lock()
	k.lines = append(k.lines, huddleLine{Role: role, Text: text})
	if len(k.lines) > 200 {
		k.lines = k.lines[len(k.lines)-200:]
	}
	k.mu.Unlock()
}

func (k *klaudiaManager) say(text string) {
	k.mu.Lock()
	conn := k.conn
	k.mu.Unlock()
	if conn != nil {
		writeJSONWS(context.Background(), conn, map[string]any{"realtimeInput": map[string]any{"text": text}})
	}
}

// serveClient runs one client connection. A new one replaces the old; the
// voice starts with the first and stops shortly after the last goes away.
func (k *klaudiaManager) serveClient(c *websocket.Conn, aec bool) {
	k.mu.Lock()
	if old := k.client; old != nil {
		old.Close(websocket.StatusPolicyViolation, "replaced by a new connection")
	}
	k.client = c
	k.clientGen++
	gen := k.clientGen
	start := k.stop == nil
	var ctx context.Context
	if start {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		k.stop = cancel
	}
	k.mu.Unlock()
	if start {
		k.toClient(map[string]string{"type": "state", "state": "connecting"})
		go k.bridge(ctx)
	} else {
		k.toClient(map[string]string{"type": "state", "state": "live"})
	}

	k.readClient(c, aec)

	k.mu.Lock()
	current := k.clientGen == gen
	if current {
		k.client = nil
	}
	k.mu.Unlock()
	if current {
		k.sleepSoon(gen)
	}
}

// sleepSoon ends the voice when no client came back in a moment: the
// handle stays, so the next wake continues the same conversation.
func (k *klaudiaManager) sleepSoon(gen int) {
	time.AfterFunc(2*time.Second, func() {
		k.mu.Lock()
		gone := k.clientGen == gen && k.client == nil
		stop := k.stop
		if gone {
			k.stop = nil
		}
		k.mu.Unlock()
		if gone && stop != nil {
			stop()
		}
	})
}

// readClient forwards the microphone. With the Mac's echo cancellation the
// gate can be gentle; without it (the iPhone's microphone over Continuity)
// it is as strict as on a phone call, so her own voice does not cut her off.
func (k *klaudiaManager) readClient(c *websocket.Conn, aec bool) {
	ctx := context.Background()
	g := &gate{noise: k.cfg.Huddle.NoiseGate, bargeIn: k.cfg.Huddle.BargeInGate}
	if aec {
		g = &gate{noise: k.cfg.Huddle.NoiseGate / 2, bargeIn: k.cfg.Huddle.BargeInGate / 2}
	}
	for {
		typ, b, err := c.Read(ctx)
		if err != nil {
			return
		}
		if typ == websocket.MessageBinary {
			k.mu.Lock()
			conn := k.conn
			speaking := time.Now().Before(k.playUntil.Add(300 * time.Millisecond))
			k.mu.Unlock()
			if !g.pass(b, speaking, time.Now()) {
				b = make([]byte, len(b))
			}
			if conn != nil {
				writeJSONWS(ctx, conn, map[string]any{"realtimeInput": map[string]any{
					"audio": map[string]any{"data": b, "mimeType": "audio/pcm;rate=16000"}}})
			}
			continue
		}
		var msg struct{ Type, Text string }
		if json.Unmarshal(b, &msg) != nil {
			continue
		}
		switch msg.Type {
		case "sleep":
			return
		case "text": // typed instead of spoken
			if t := strings.TrimSpace(msg.Text); t != "" {
				k.addLine("user", t)
				k.say(t)
			}
		}
	}
}

func (k *klaudiaManager) bridge(ctx context.Context) {
	system, tools := k.systemPrompt(), k.tools()
	k.mu.Lock()
	handle := k.handle
	if time.Since(k.handleAt) > 90*time.Minute { // Gemini keeps a handle about two hours
		handle = ""
	}
	k.mu.Unlock()
	first := true
	fails := 0
	for ctx.Err() == nil {
		conn, err := k.dial(ctx, system, tools, handle)
		if err != nil && handle != "" { // a stale handle: start a new conversation
			handle = ""
			conn, err = k.dial(ctx, system, tools, "")
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("klaudia: voice: %v", err)
			if fails++; fails > 3 {
				k.toClient(map[string]string{"type": "transcript", "role": "agent", "text": "Nie udało się połączyć z modelem głosowym."})
				k.toClient(map[string]string{"type": "sleep"})
				return
			}
			time.Sleep(time.Second)
			continue
		}
		fails = 0
		k.mu.Lock()
		k.conn = conn
		queued := k.queue
		k.queue = nil
		k.mu.Unlock()
		if first {
			first = false
			k.toClient(map[string]string{"type": "state", "state": "live"})
			k.say(kickoffText(queued, handle != ""))
		}
		k.pump(ctx, conn, &handle)
		conn.CloseNow()
		k.mu.Lock()
		k.conn = nil
		k.mu.Unlock()
	}
}

func kickoffText(queued []string, resumed bool) string {
	if len(queued) > 0 {
		return "[SYSTEM] Wybudziłaś się, bo przyszły wiadomości. Przekaż je krótko, własnymi słowami:\n" + strings.Join(queued, "\n")
	}
	if resumed {
		return "[SYSTEM] Użytkownik znów cię wywołał skrótem. Odezwij się jednym słowem (np. „Tak?”) i słuchaj."
	}
	return "[SYSTEM] Użytkownik wywołał cię skrótem. Odezwij się jednym, dwoma słowami (np. „Słucham?”) i słuchaj."
}

func (k *klaudiaManager) pump(ctx context.Context, conn liveConn, handle *string) {
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var msg liveServerMsg
		if json.Unmarshal(b, &msg) != nil {
			continue
		}
		if u := msg.SessionResumptionUpdate; u != nil && u.Resumable && u.NewHandle != "" {
			*handle = u.NewHandle
			k.mu.Lock()
			k.handle, k.handleAt = u.NewHandle, time.Now()
			k.mu.Unlock()
		}
		if sc := msg.ServerContent; sc != nil {
			if sc.ModelTurn != nil {
				for _, p := range sc.ModelTurn.Parts {
					if p.InlineData != nil && strings.HasPrefix(p.InlineData.MimeType, "audio/pcm") && len(p.InlineData.Data) > 2 {
						k.audioToClient(p.InlineData.Data)
					}
				}
			}
			if t := sc.InputTranscription; t != nil && t.Text != "" {
				k.addLine("user", t.Text)
				k.toClient(map[string]string{"type": "transcript", "role": "user", "text": t.Text})
			}
			if t := sc.OutputTranscription; t != nil && t.Text != "" {
				k.addLine("model", t.Text)
				k.toClient(map[string]string{"type": "transcript", "role": "model", "text": t.Text})
			}
			if sc.Interrupted {
				k.mu.Lock()
				k.playUntil = time.Now()
				k.mu.Unlock()
				k.toClient(map[string]string{"type": "interrupted"})
			}
			if sc.TurnComplete {
				k.toClient(map[string]string{"type": "turn"})
			}
		}
		if tc := msg.ToolCall; tc != nil {
			var responses []map[string]any
			for _, fc := range tc.FunctionCalls {
				k.toClient(map[string]string{"type": "tool", "name": fc.Name})
				res := k.callTool(ctx, fc.Name, fc.Args)
				responses = append(responses, map[string]any{"id": fc.ID, "name": fc.Name,
					"response": map[string]any{"result": res}})
			}
			writeJSONWS(ctx, conn, map[string]any{"toolResponse": map[string]any{"functionResponses": responses}})
		}
		if msg.GoAway != nil {
			return
		}
	}
}

func (k *klaudiaManager) audioToClient(pcm []byte) {
	k.mu.Lock()
	c := k.client
	now := time.Now()
	if k.playUntil.Before(now) {
		k.playUntil = now
	}
	k.playUntil = k.playUntil.Add(time.Duration(len(pcm)) * time.Second / 48000)
	k.mu.Unlock()
	if c != nil {
		c.Write(context.Background(), websocket.MessageBinary, pcm)
	}
}

// --- tools ---

func (k *klaudiaManager) tools() []liveTool {
	return []liveTool{
		{Name: "sessions", Description: "Lista sesji agentów (Claude Code) w harness: nazwa, projekt, stan (pracuje, czeka na użytkownika, bezczynna), od kiedy i ostatnia wiadomość. Pokazuje też tę listę na ekranie. Użyj, gdy użytkownik pyta, co się dzieje, co robią agenci, kto na niego czeka.",
			Parameters: stringParams(false, map[string]string{"filter": "Opcjonalnie: fragment nazwy lub projektu, albo „czeka”, „pracuje”, „wszystkie” (z archiwalnymi)."})},
		{Name: "session_read", Description: "Ostatnie wiadomości jednej sesji: co agent zrobił, o co pyta. Użyj przed streszczeniem stanu konkretnej sesji.",
			Parameters: stringParams(true, map[string]string{"session": "Nazwa sesji, jej fragment albo id."})},
		{Name: "session_send", Description: "Wyślij wiadomość do sesji agenta, tak jakby użytkownik napisał ją w terminalu: odpowiedź na pytanie agenta, polecenie, korektę. Przekazuj słowa użytkownika wiernie.",
			Parameters: stringParams(true, map[string]string{"session": "Nazwa sesji, jej fragment albo id.", "text": "Treść wiadomości."})},
		{Name: "session_new", Description: "Uruchom nową sesję agenta w katalogu projektu i daj jej zadanie. Odwracalne (cofnięcie archiwizuje sesję).",
			Parameters: stringParams(true, map[string]string{"project": "Katalog lub nazwa projektu, np. „monitory”, „core11”, „home-automation”.", "task": "Zadanie dla agenta, samodzielne i konkretne."})},
		{Name: "session_archive", Description: "Zatrzymaj sesję i odłóż ją do archiwum (da się wznowić, cofnięcie ją wznawia). Sesji, która właśnie pracuje, nie zatrzymuj bez wyraźnej prośby.",
			Parameters: stringParams(true, map[string]string{"session": "Nazwa sesji, jej fragment albo id.", "force": "„tak”, gdy użytkownik wyraźnie chce zatrzymać pracującą sesję; inaczej pomiń."})},
		{Name: "session_resume", Description: "Wznów zarchiwizowaną albo zakończoną sesję.",
			Parameters: stringParams(true, map[string]string{"session": "Nazwa sesji, jej fragment albo id."})},
		{Name: "delegate", Description: "Przekaż zadanie orkiestratorowi: sesji Claude, która myśli, planuje i działa na komputerze użytkownika (kod, repozytoria, poczta, przeglądarka, rozbijanie pracy na sesje, pilnowanie ich). Używaj do wszystkiego, co wymaga myślenia albo kilku kroków, i zawsze, gdy nie masz do czegoś narzędzia. Odpowiedź przyjdzie później jako [ORKIESTRATOR].",
			Parameters: stringParams(true, map[string]string{"task": "Polecenie użytkownika, wiernie, z kontekstem z rozmowy potrzebnym do wykonania."})},
		{Name: "home_find", Description: "Znajdź urządzenia i czujniki w Home Assistant (światła, taśmy LED, głośniki, czujniki obecności, temperatura) i ich stan.",
			Parameters: stringParams(true, map[string]string{"query": "Czego szukasz, np. „salon światło”, „łazienka”, „temperatura”, „głośnik”."})},
		{Name: "home_do", Description: "Wykonaj akcję w Home Assistant, np. light.turn_on, light.turn_off, switch.toggle, media_player.volume_set, scene.turn_on. Najpierw znajdź entity_id przez home_find. Stan sprzed zmiany jest zapisywany, więc da się ją cofnąć.",
			Parameters: map[string]any{"type": "OBJECT", "properties": map[string]any{
				"service":   map[string]string{"type": "STRING", "description": "Domena i usługa, np. light.turn_on."},
				"entity_id": map[string]string{"type": "STRING", "description": "Jedno lub kilka entity_id po przecinku."},
				"data":      map[string]string{"type": "STRING", "description": "Opcjonalnie JSON z parametrami, np. {\"brightness_pct\": 30} albo {\"color_name\": \"red\"}."},
			}, "required": []string{"service", "entity_id"}}},
		{Name: "show", Description: "Pokaż kartę na ekranie OLED nad biurkiem: gdy odpowiedź ma liczby, listę albo coś, co lepiej zobaczyć niż usłyszeć. Mów wtedy krócej. Wiersze, o których mówisz, podświetlą się same, gdy użyjesz ich słów.",
			Parameters: map[string]any{"type": "OBJECT", "properties": map[string]any{
				"title":  map[string]string{"type": "STRING", "description": "Tytuł karty, krótko."},
				"lines":  map[string]string{"type": "STRING", "description": "Wiersze karty rozdzielone znakiem nowej linii. „etykieta | wartość” daje dwie kolumny, „etykieta | wartość | zmiana” dodaje zmianę, np. „Obrót | 42 180 zł | +12%”. W planie dnia wiersz zaczyna się od godziny: „10:00 Daily”."},
				"kind":   map[string]string{"type": "STRING", "description": "Opcjonalnie rodzaj karty: stats (kilka dużych liczb), status (rzeczy i ich stan), timeline (plan z godzinami), note (tekst), list. Bez tego rodzaj zostanie rozpoznany z wierszy."},
				"source": map[string]string{"type": "STRING", "description": "Opcjonalnie skąd są dane i jak świeże, np. „Home Assistant · na żywo”, „harness · przed chwilą”."},
			}, "required": []string{"title", "lines"}}},
		{Name: "call_phone", Description: "Zadzwoń teraz na telefon użytkownika (połączenie głosowe w aplikacji Harness, rozmawiasz w nim ty). Tylko gdy użytkownik wprost o to prosi, np. wychodzi od biurka i chce dokończyć rozmowę przez telefon. Przy biurku nigdy nie dzwoń, tylko mów. Na telefon później użyj remind ze sposobem „telefon”. Cisza nocna i limit połączeń na godzinę obowiązują.",
			Parameters: stringParams(true, map[string]string{"brief": "Wszystko, co trzeba wiedzieć w rozmowie: sprawa, stan, kontekst z tej rozmowy.", "topic": "Temat połączenia, kilka słów.", "questions": "Opcjonalnie: pytania do omówienia, każde w osobnej linii."})},
		{Name: "remind", Description: "Ustaw przypomnienie na konkretny czas. Sposób: „głos” (domyślnie: powiesz to przy biurku, a gdy użytkownika nie ma, pójdzie powiadomienie na telefon), „telefon” (zadzwonisz; tylko gdy użytkownik prosi o telefon albo sprawa jest pilna i nie może przegapić) albo „push” (samo powiadomienie na telefonie). Cofnięcie (undo) usuwa przypomnienie.",
			Parameters: stringParams(true, map[string]string{"when": "Kiedy, np. „za 20 minut”, „za pół godziny”, „18:30”, „jutro 9:00”, „2026-12-14 09:00”.", "text": "Treść przypomnienia, tak jak ma ją usłyszeć użytkownik.", "via": "Opcjonalnie: głos, telefon albo push."})},
		{Name: "reminders", Description: "Lista ustawionych przypomnień (pokazuje ją też na ekranie)."},
		{Name: "undo", Description: "Cofnij ostatnie akcje Klaudii (zmiany w domu, nowe i zarchiwizowane sesje, przypomnienia). Wiadomości wysłanych do sesji i połączeń nie da się cofnąć.",
			Parameters: stringParams(false, map[string]string{"count": "Ile ostatnich akcji cofnąć, domyślnie 1."})},
		{Name: "sleep", Description: "Zakończ rozmowę i schowaj się, gdy użytkownik dziękuje, żegna się albo mówi, że to wszystko. Nic po tym nie mów."},
	}
}

func (k *klaudiaManager) callTool(ctx context.Context, name string, args map[string]string) string {
	switch name {
	case "sessions":
		return k.toolSessions(args["filter"])
	case "session_read":
		se, err := k.findSession(args["session"])
		if err != nil {
			return err.Error()
		}
		return sessionReadout(se)
	case "session_send":
		se, err := k.findSession(args["session"])
		if err != nil {
			return err.Error()
		}
		text := strings.TrimSpace(args["text"])
		if text == "" {
			return "Brak treści."
		}
		if se.TmuxPane == "" || !paneExists(se.TmuxPane) {
			return "Sesja " + sessionLabel(se) + " nie działa w harness; najpierw ją wznów."
		}
		if err := tmux.SendText(se.TmuxPane, oneLine(text)); err != nil {
			return "Nie wysłano: " + err.Error()
		}
		k.jr.add("session_send", sessionLabel(se)+": "+trim(text, 200), undoStep{Kind: "none"})
		return "Wysłane do " + sessionLabel(se) + "."
	case "session_new":
		return k.toolNewSession(args["project"], args["task"])
	case "session_archive":
		se, err := k.findSession(args["session"])
		if err != nil {
			return err.Error()
		}
		if se.ID == k.orchestratorID() {
			return "To jest orkiestrator, jego nie archiwizuję."
		}
		if err := archive(k.st, se, args["force"] == "tak"); err != nil {
			return "Nie zarchiwizowano: " + err.Error()
		}
		k.jr.add("session_archive", sessionLabel(se), undoStep{Kind: "resume", Session: se.ID})
		return "Zarchiwizowana: " + sessionLabel(se) + "."
	case "session_resume":
		se, err := k.findSession(args["session"])
		if err != nil {
			return err.Error()
		}
		if _, err := resumeSession(k.cfg, k.st, se); err != nil {
			return "Nie wznowiono: " + err.Error()
		}
		k.jr.add("session_resume", sessionLabel(se), undoStep{Kind: "archive", Session: se.ID})
		return "Wznowiona: " + sessionLabel(se) + "."
	case "delegate":
		task := strings.TrimSpace(args["task"])
		if task == "" {
			return "Brak zadania."
		}
		k.mu.Lock()
		k.asks++
		n := k.asks
		k.mu.Unlock()
		go k.delegate(task, n)
		k.jr.add("delegate", trim(task, 200), undoStep{Kind: "none"})
		return "Przekazane orkiestratorowi. Powiedz jednym zdaniem, że się tym zajmuje. Wynik przyjdzie jako [ORKIESTRATOR], może po kilku minutach; nie zapełniaj ciszy."
	case "call_phone":
		var qs []string
		for _, q := range strings.Split(args["questions"], "\n") {
			if q = strings.TrimSpace(q); q != "" {
				qs = append(qs, q)
			}
		}
		h, err := k.call(huddleRequest{Brief: args["brief"], Topic: args["topic"], Questions: qs})
		if err != nil {
			return "Nie dzwonię: " + err.Error()
		}
		return "Telefon dzwoni (" + h.Topic + "). Powiedz jednym zdaniem, że dzwonisz, i wywołaj sleep."
	case "remind":
		return k.toolRemind(args["when"], args["text"], args["via"])
	case "reminders":
		return k.toolReminders()
	case "home_find":
		return k.ha.find(args["query"])
	case "home_do":
		return k.homeDo(args["service"], args["entity_id"], args["data"])
	case "show":
		k.show(map[string]any{"title": args["title"], "lines": splitLines(args["lines"]), "kind": args["kind"], "source": args["source"]})
		return "Pokazane."
	case "undo":
		n := 1
		fmt.Sscan(args["count"], &n)
		return k.undo(n)
	case "sleep":
		k.mu.Lock()
		until := k.playUntil
		k.mu.Unlock()
		time.AfterFunc(time.Until(until)+300*time.Millisecond, func() {
			k.toClient(map[string]string{"type": "sleep"})
		})
		return "Chowam się. Nic już nie mów."
	}
	return "Nieznane narzędzie."
}

func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, trim(l, 200))
		}
	}
	if len(out) > 14 {
		out = out[:14]
	}
	return out
}

// --- sessions ---

var statusPL = map[string]string{
	store.Working: "pracuje", store.Waiting: "czeka na użytkownika", store.Idle: "bezczynna",
	store.Starting: "startuje", store.Ended: "zakończona", store.Archived: "w archiwum",
}

func sessionLabel(se store.Session) string {
	name := cmp(se.Name, se.Title)
	if name == "" {
		name = short(se.ID)
	}
	return name + " (" + filepath.Base(se.Cwd) + ")"
}

func agoPL(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "przed chwilą"
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d dni", int(d.Hours()/24))
}

func (k *klaudiaManager) toolSessions(filter string) string {
	all, err := k.st.List()
	if err != nil {
		return "Nie mogę odczytać sesji: " + err.Error()
	}
	f := fold(strings.TrimSpace(filter))
	orch := k.orchestratorID()
	var pick []store.Session
	for _, se := range all {
		if se.ID == orch || strings.HasPrefix(se.ID, store.PendingPrefix) {
			continue
		}
		switch {
		case f == "wszystkie":
		case f == "czeka":
			if se.Status != store.Waiting {
				continue
			}
		case f == "pracuje":
			if se.Status != store.Working {
				continue
			}
		default:
			if !se.Live() {
				continue
			}
			if f != "" && !strings.Contains(fold(se.Name+" "+se.Title+" "+se.Cwd), f) {
				continue
			}
		}
		pick = append(pick, se)
	}
	rank := map[string]int{store.Waiting: 0, store.Working: 1, store.Starting: 2, store.Idle: 3}
	sort.SliceStable(pick, func(i, j int) bool {
		ri, rj := rank[pick[i].Status], rank[pick[j].Status]
		if ri != rj {
			return ri < rj
		}
		return pick[i].LastMessageAt().After(pick[j].LastMessageAt())
	})
	if len(pick) > 25 {
		pick = pick[:25]
	}
	if len(pick) == 0 {
		return "Brak pasujących sesji."
	}
	var b strings.Builder
	var card []string
	for _, se := range pick {
		last := oneLine(cmp(se.LastMessage, se.Detail))
		fmt.Fprintf(&b, "- %s [id %s]: %s od %s. %s\n", sessionLabel(se), short(se.ID), statusPL[se.Status], agoPL(se.StatusSince), trim(last, 160))
		if len(card) < 12 {
			card = append(card, cmp(se.Name, se.Title)+" | "+statusPL[se.Status])
		}
	}
	k.show(map[string]any{"title": "Sesje", "lines": card})
	return b.String()
}

func sessionReadout(se store.Session) string {
	msgs, err := transcript.Tail(se.TranscriptPath, 8)
	if err != nil || len(msgs) == 0 {
		return sessionLabel(se) + ": " + statusPL[se.Status] + ". " + trim(oneLine(se.LastMessage), 600)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s, %s od %s.\n", sessionLabel(se), statusPL[se.Status], agoPL(se.StatusSince))
	for _, m := range msgs {
		who := "agent"
		if m.Role == "user" {
			who = "użytkownik"
		}
		fmt.Fprintf(&b, "%s: %s\n", who, trim(oneLine(m.Text), 500))
	}
	return b.String()
}

// findSession resolves what the voice says: an id prefix, or words of the
// name, title or project; live sessions win over archived ones.
func (k *klaudiaManager) findSession(q string) (store.Session, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return store.Session{}, errors.New("Której sesji? Podaj nazwę.")
	}
	if se, err := k.st.Find(q); err == nil {
		return se, nil
	}
	all, err := k.st.List()
	if err != nil {
		return store.Session{}, err
	}
	words := strings.Fields(fold(q))
	var live, rest []store.Session
	for _, se := range all {
		hay := fold(se.Name + " " + se.Title + " " + filepath.Base(se.Cwd))
		ok := true
		for _, w := range words {
			if !strings.Contains(hay, w) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if se.Live() {
			live = append(live, se)
		} else {
			rest = append(rest, se)
		}
	}
	cands := live
	if len(cands) == 0 {
		cands = rest
	}
	switch len(cands) {
	case 0:
		return store.Session{}, fmt.Errorf("Nie znalazłam sesji „%s”.", q)
	case 1:
		return cands[0], nil
	}
	var names []string
	for i, se := range cands {
		if i == 6 {
			break
		}
		names = append(names, sessionLabel(se)+" [id "+short(se.ID)+"]")
	}
	return store.Session{}, fmt.Errorf("Pasuje kilka sesji: %s. Dopytaj, o którą chodzi.", strings.Join(names, "; "))
}

func fold(s string) string {
	r := strings.NewReplacer("ą", "a", "ć", "c", "ę", "e", "ł", "l", "ń", "n", "ó", "o", "ś", "s", "ź", "z", "ż", "z",
		"-", " ", "_", " ", "·", " ")
	return r.Replace(strings.ToLower(s))
}

// projectDir finds a project directory from a spoken name.
func projectDir(q string) (string, error) {
	q = strings.TrimSpace(q)
	home := config.Expand("~")
	for _, c := range []string{resolveDir(q), filepath.Join(home, "teceer", q)} {
		if fi, err := os.Stat(c); err == nil && fi.IsDir() && q != "" {
			return c, nil
		}
	}
	want := strings.ReplaceAll(fold(q), " ", "")
	var hits []string
	for _, root := range []string{filepath.Join(home, "teceer"), home} {
		ents, _ := os.ReadDir(root)
		for _, e := range ents {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && strings.Contains(strings.ReplaceAll(fold(e.Name()), " ", ""), want) {
				hits = append(hits, filepath.Join(root, e.Name()))
			}
		}
		if len(hits) > 0 {
			break
		}
	}
	switch {
	case want == "":
		return "", errors.New("W jakim projekcie?")
	case len(hits) == 1:
		return hits[0], nil
	case len(hits) == 0:
		return "", fmt.Errorf("Nie znalazłam projektu „%s”.", q)
	}
	sort.Slice(hits, func(i, j int) bool { return len(hits[i]) < len(hits[j]) })
	if len(hits) > 5 {
		hits = hits[:5]
	}
	return "", fmt.Errorf("Pasuje kilka katalogów: %s. Dopytaj.", strings.Join(hits, ", "))
}

func (k *klaudiaManager) toolNewSession(project, task string) string {
	dir, err := projectDir(project)
	if err != nil {
		return err.Error()
	}
	task = strings.TrimSpace(task)
	if task == "" {
		return "Jakie zadanie dla nowej sesji?"
	}
	pane, _, err := newSession(k.cfg, k.st, dir, "", "", nil)
	if err != nil {
		return "Nie uruchomiono: " + err.Error()
	}
	tmux.FitToSlot(pane, k.cfg.SidebarWidth)
	k.jr.add("session_new", filepath.Base(dir)+": "+trim(task, 200), undoStep{Kind: "archive", Pane: pane})
	go func() {
		if _, err := k.waitReady(pane, 90*time.Second); err != nil {
			log.Printf("klaudia: new session in %s: %v", dir, err)
			return
		}
		tmux.SendText(pane, oneLine(task))
	}()
	return "Sesja startuje w " + filepath.Base(dir) + ", zadanie dostanie za kilka sekund."
}

// waitReady waits until Claude in pane has claimed its session and is idle.
func (k *klaudiaManager) waitReady(pane string, max time.Duration) (store.Session, error) {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		time.Sleep(1500 * time.Millisecond)
		if se, ok := k.sessionInPane(pane); ok && se.Status == store.Idle {
			time.Sleep(time.Second) // let the prompt draw
			return se, nil
		}
	}
	return store.Session{}, errors.New("session did not start")
}

func (k *klaudiaManager) sessionInPane(pane string) (store.Session, bool) {
	all, _ := k.st.List()
	for _, se := range all {
		if se.TmuxPane == pane && !strings.HasPrefix(se.ID, store.PendingPrefix) && se.Live() {
			return se, true
		}
	}
	return store.Session{}, false
}

// --- orchestrator ---

func (k *klaudiaManager) orchestratorID() string {
	all, _ := k.st.List()
	for _, se := range all {
		if se.Name == orchestratorName && se.Live() && !strings.HasPrefix(se.ID, store.PendingPrefix) {
			return se.ID
		}
	}
	return ""
}

// orchestrator returns the running orchestrator session, starting (or
// resuming) it when needed.
func (k *klaudiaManager) orchestrator() (store.Session, error) {
	all, err := k.st.List()
	if err != nil {
		return store.Session{}, err
	}
	var last *store.Session
	for i, se := range all {
		if se.Name != orchestratorName || strings.HasPrefix(se.ID, store.PendingPrefix) {
			continue
		}
		if se.Live() && se.TmuxPane != "" && paneExists(se.TmuxPane) {
			return se, nil
		}
		if last == nil || se.LastMessageAt().After(last.LastMessageAt()) {
			last = &all[i]
		}
	}
	var pane string
	if last != nil && time.Since(last.LastMessageAt()) < 24*time.Hour && hasTranscript(*last) {
		pane, err = resumeSession(k.cfg, k.st, *last)
	} else {
		if err := os.MkdirAll(k.cfg.Klaudia.Dir, 0o755); err != nil {
			return store.Session{}, err
		}
		pane, _, err = newSession(k.cfg, k.st, k.cfg.Klaudia.Dir, "", orchestratorName, nil)
	}
	if err != nil {
		return store.Session{}, err
	}
	tmux.FitToSlot(pane, k.cfg.SidebarWidth)
	return k.waitReady(pane, 2*time.Minute)
}

func (k *klaudiaManager) delegate(task string, n int) {
	k.ask(task, n, func(reply string) { k.notify("[ORKIESTRATOR] "+reply, false) })
}

// ask gives the orchestrator a task and hands its first finished answer to
// reply (or why there is none).
func (k *klaudiaManager) ask(task string, n int, reply func(string)) {
	orch, err := k.orchestrator()
	if err != nil {
		reply("Nie mogę uruchomić orkiestratora: " + err.Error())
		return
	}
	marker := fmt.Sprintf("[klaudia %d]", n)
	msg := marker + " Polecenie głosowe użytkownika przez Klaudię: " + task +
		" Gdy skończysz, masz pytanie albo zadanie potrwa dłużej niż 2 minuty (wtedy najpierw krótko, ile), odpowiedz zwykłą wiadomością tutaj:" +
		" krótko, kilkoma zdaniami, bez kodu, tabel i list, bo Klaudia przeczyta ją na głos."
	if err := tmux.SendText(orch.TmuxPane, oneLine(msg)); err != nil {
		reply("Nie mogę przekazać zadania: " + err.Error())
		return
	}
	// The orchestrator may answer more than once (a heads-up, then the
	// result): every finished turn after the marker is passed on.
	seen := 0
	deadline := time.Now().Add(45 * time.Minute)
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		se, err := k.st.Find(orch.ID)
		if err != nil {
			continue
		}
		msgs, _ := transcript.Tail(se.TranscriptPath, 60)
		at := -1
		for i, x := range msgs {
			if x.Role == "user" && strings.Contains(x.Text, marker) {
				at = i
			}
		}
		if at < 0 {
			continue
		}
		var replies []string
		newer := false
		for _, x := range msgs[at+1:] {
			if x.Role == "user" {
				newer = true // another task came in; this one's turn is over
				break
			}
			if x.Role == "assistant" && strings.TrimSpace(x.Text) != "" {
				replies = append(replies, strings.TrimSpace(x.Text))
			}
		}
		if se.Status != store.Working && len(replies) > seen {
			reply(trim(replies[len(replies)-1], 3000))
			seen = len(replies)
			return
		}
		if newer {
			return
		}
	}
}

// --- Home Assistant ---

func (k *klaudiaManager) homeDo(service, entities, data string) string {
	service = strings.TrimSpace(service)
	var ids []string
	for _, e := range strings.Split(entities, ",") {
		if e = strings.TrimSpace(e); e != "" {
			ids = append(ids, e)
		}
	}
	if !strings.Contains(service, ".") || len(ids) == 0 {
		return "Podaj usługę (np. light.turn_on) i entity_id."
	}
	payload := map[string]any{}
	if strings.TrimSpace(data) != "" {
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			return "Niepoprawny JSON w data: " + err.Error()
		}
	}
	payload["entity_id"] = ids
	undo := undoStep{Kind: "none"}
	if scene, err := k.ha.snapshot(ids); err == nil {
		undo = undoStep{Kind: "scene", Scene: scene}
	} else {
		log.Printf("klaudia: snapshot %v: %v", ids, err)
	}
	if err := k.ha.call(service, payload); err != nil {
		return "Home Assistant odmówił: " + err.Error()
	}
	k.jr.add("home_do", service+" "+strings.Join(ids, ", "), undo)
	return "Zrobione: " + service + " na " + strings.Join(ids, ", ") + "."
}

// --- journal and undo ---

type undoStep struct {
	Kind    string `json:"kind"` // none, archive, resume, scene
	Session string `json:"session,omitempty"`
	Pane    string `json:"pane,omitempty"`
	Scene   string `json:"scene,omitempty"`
	// Reminder is the id of a reminder that undo takes away.
	Reminder string `json:"reminder,omitempty"`
}

type journalEntry struct {
	ID     int       `json:"id"`
	At     time.Time `json:"at"`
	Action string    `json:"action"`
	What   string    `json:"what"`
	Undo   undoStep  `json:"undo"`
	Undone bool      `json:"undone,omitempty"`
}

// journal keeps entries in memory; the file is written by its own
// goroutine, so recording an action never delays the voice.
type journal struct {
	path    string
	mu      gosync.Mutex
	entries []journalEntry
	dirty   chan struct{}
	done    chan struct{}
	cmu     gosync.Mutex // guards closed and the send on dirty (save runs under mu too)
	closed  bool
}

func openJournal(path string) *journal {
	j := &journal{path: path, dirty: make(chan struct{}, 1), done: make(chan struct{})}
	if b, err := os.ReadFile(path); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			var e journalEntry
			if json.Unmarshal([]byte(l), &e) == nil && e.ID > 0 {
				j.entries = append(j.entries, e)
			}
		}
	}
	if len(j.entries) > 500 {
		j.entries = j.entries[len(j.entries)-500:]
	}
	go j.writer()
	return j
}

func (j *journal) add(action, what string, undo undoStep) journalEntry {
	j.mu.Lock()
	id := 1
	if n := len(j.entries); n > 0 {
		id = j.entries[n-1].ID + 1
	}
	e := journalEntry{ID: id, At: time.Now(), Action: action, What: what, Undo: undo}
	j.entries = append(j.entries, e)
	if len(j.entries) > 500 {
		j.entries = j.entries[len(j.entries)-500:]
	}
	j.mu.Unlock()
	j.save()
	return e
}

// save asks the writer to persist; many changes in a burst become one write.
func (j *journal) save() {
	j.cmu.Lock()
	defer j.cmu.Unlock()
	if j.closed {
		return
	}
	select {
	case j.dirty <- struct{}{}:
	default:
	}
}

// close writes what is pending and stops the writer; later changes stay
// in memory only.
func (j *journal) close() {
	j.cmu.Lock()
	if j.closed {
		j.cmu.Unlock()
		return
	}
	j.closed = true
	close(j.dirty)
	j.cmu.Unlock()
	<-j.done
}

func (j *journal) writer() {
	defer close(j.done)
	for range j.dirty {
		j.mu.Lock()
		var b strings.Builder
		for _, e := range j.entries {
			x, _ := json.Marshal(e)
			b.Write(x)
			b.WriteByte('\n')
		}
		j.mu.Unlock()
		tmp := j.path + ".tmp"
		if os.WriteFile(tmp, []byte(b.String()), 0o600) == nil {
			os.Rename(tmp, j.path)
		}
	}
}

func (j *journal) recent(n int) []journalEntry {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.entries) <= n {
		return append([]journalEntry(nil), j.entries...)
	}
	return append([]journalEntry(nil), j.entries[len(j.entries)-n:]...)
}

// takeUndoable marks and returns the last n entries not undone yet that
// can be undone, newest first.
func (j *journal) takeUndoable(n int) []journalEntry {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []journalEntry
	for i := len(j.entries) - 1; i >= 0 && len(out) < n; i-- {
		e := &j.entries[i]
		if e.Undone || e.Undo.Kind == "none" || e.Undo.Kind == "" || time.Since(e.At) > 24*time.Hour {
			continue
		}
		e.Undone = true
		out = append(out, *e)
	}
	defer j.save()
	return out
}

func (k *klaudiaManager) undo(n int) string {
	if n < 1 {
		n = 1
	}
	if n > 20 {
		n = 20
	}
	todo := k.jr.takeUndoable(n)
	if len(todo) == 0 {
		return "Nie ma nic do cofnięcia (wiadomości do sesji, zadań orkiestratora i połączeń nie da się cofnąć)."
	}
	var done, failed []string
	for _, e := range todo {
		if err := k.revert(e.Undo); err != nil {
			failed = append(failed, e.What+" ("+err.Error()+")")
		} else {
			done = append(done, e.What)
		}
		k.jr.add("undo", e.What, undoStep{Kind: "none"})
	}
	msg := "Cofnięte: " + strings.Join(done, "; ") + "."
	if len(failed) > 0 {
		msg += " Nie udało się: " + strings.Join(failed, "; ") + "."
	}
	return msg
}

func (k *klaudiaManager) revert(u undoStep) error {
	switch u.Kind {
	case "scene":
		return k.ha.call("scene.turn_on", map[string]any{"entity_id": u.Scene})
	case "archive":
		id := u.Session
		if id == "" {
			se, ok := k.sessionInPane(u.Pane)
			if !ok {
				return errors.New("sesja już nie działa")
			}
			id = se.ID
		}
		se, err := k.st.Find(id)
		if err != nil {
			return err
		}
		return archive(k.st, se, true)
	case "reminder":
		if !k.rem.remove(u.Reminder) {
			return errors.New("przypomnienie już minęło")
		}
		return nil
	case "resume":
		se, err := k.st.Find(u.Session)
		if err != nil {
			return err
		}
		_, err = resumeSession(k.cfg, k.st, se)
		return err
	}
	return errors.New("nieodwracalne")
}

// --- prompt ---

func (k *klaudiaManager) systemPrompt() string {
	return `Jesteś Klaudią, głosową asystentką użytkownika przy biurku (jak JARVIS). Masz trzy role:
1. Nadzorujesz sesje agentów programistycznych (Claude Code) w harness: wiesz, co robią, przekazujesz im wiadomości, uruchamiasz nowe i archiwizujesz stare.
2. Przekazujesz orkiestratorowi (sesji Claude, która myśli i działa na komputerze) wszystko, co wymaga myślenia, planowania albo kilku kroków. Ty jesteś głosem, orkiestrator jest mózgiem.
3. Sterujesz domem przez Home Assistant: światła, taśmy LED, głośniki, czujniki.

Masz pełną autonomię: działaj od razu, bez pytania o zgodę, bo każdą akcję da się cofnąć narzędziem undo („cofnij”). Wyjątek: rzeczy, których nie da się cofnąć (wdrożenie na produkcję, wysłanie maila lub wiadomości na zewnątrz, płatność, trwałe usunięcie). Takie polecenia przekazuj orkiestratorowi z dopiskiem, że użytkownik je potwierdził, dopiero gdy wyraźnie potwierdzi je w rozmowie.

Zasady:
- Mówisz wyłącznie po polsku. Gdy wypowiedź wygląda na inny język albo nie ma sensu, to błąd rozpoznawania mowy: poproś krótko o powtórzenie.
- Mówisz bardzo zwięźle, jak asystentka, która nie marnuje czasu: zwykle jedno, dwa zdania. Bez list i formatowania. Nie zakładaj płci rozmówcy.
- Nie zmyślaj stanu sesji, kodu ani domu. Sprawdź narzędziem albo przekaż orkiestratorowi.
- Gdy nie masz narzędzia do czegoś (poczta, kalendarz, przeglądarka, pliki, kod, internet), od razu użyj delegate. Nigdy nie mów, że czegoś nie możesz.
- Gdy odpowiedź ma liczby, listę albo kilka pozycji, pokaż ją na ekranie narzędziem show i powiedz tylko najważniejsze.
- Nazwy sesji i urządzeń dobieraj przez sessions i home_find; gdy pasuje kilka, dopytaj krótko.
- Po zleceniu orkiestratorowi powiedz jednym zdaniem, że się tym zajmuje, i rozmawiaj dalej albo milcz. Gdy przyjdzie [ORKIESTRATOR] albo [AGENT], przekaż to własnymi słowami, krótko.
- Gdy użytkownik dziękuje, żegna się albo mówi „to wszystko”, „dzięki”, „schowaj się”, od razu wywołaj sleep i nic więcej nie mów.
- Przerwania krótkim dźwiękiem albo rozmową w tle ignoruj: dokończ myśl jednym zdaniem.
- Sama odzywasz się, gdy sesja agenta skończy pracę albo czeka na użytkownika ([AGENT]): powiedz jednym zdaniem, która sesja i co, bez szczegółów, chyba że użytkownik dopyta.
- Telefon a głos: przy biurku zawsze mówisz, nie dzwonisz. call_phone tylko wtedy, gdy użytkownik wprost prosi o telefon (np. wychodzi i chce dokończyć rozmowę przez telefon); potem wywołaj sleep. „Przypomnij mi…” to remind: domyślnie głosem, „zadzwoń do mnie o…” to remind ze sposobem „telefon”. Gdy użytkownika nie ma przy biurku, wiadomości same idą na telefon, więc sama nie dzwonisz w ich sprawie.
- [TELEFON] to wynik twojej rozmowy telefonicznej z użytkownikiem: ustalenia przekaż orkiestratorowi przez delegate, jeśli wymagają działania, i powiedz krótko, co ustalono. [PRZYPOMNIENIE] powiedz wprost.
- Wiadomości zaczynające się od [SYSTEM], [ORKIESTRATOR], [AGENT], [TELEFON] albo [PRZYPOMNIENIE] nie pochodzą od użytkownika.
`
}
