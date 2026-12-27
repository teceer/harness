package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	gosync "sync"
	"syscall"
	"time"

	"github.com/teceer/harness/internal/ansi"
	"github.com/teceer/harness/internal/config"
	"github.com/teceer/harness/internal/store"
	"github.com/teceer/harness/internal/tmux"
	"github.com/teceer/harness/internal/transcript"
)

//go:embed web/index.html web/board.html
var webFS embed.FS

// cmdServe runs the remote control: the same session list as the sidebar,
// readable and answerable from a phone.
//
// It listens on loopback only. Reaching it from the tailnet goes through
// `tailscale serve`, which proxies to 127.0.0.1: that keeps the listener
// off every real interface, and the connection is accepted by Tailscale —
// already allowed through the macOS firewall, which silently drops inbound
// connections to an unsigned binary like this one.
func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	port := fs.Int("port", 7777, "port")
	addr := fs.String("addr", "127.0.0.1", "address to listen on")
	noTailscale := fs.Bool("no-tailscale", false, "do not publish through `tailscale serve`")
	noNotify := fs.Bool("no-notify", false, "do not push notifications (a second instance beside the main one)")
	fs.Parse(args)

	return withStore(func(cfg *config.Config, st *store.Store) error {
		token, err := webToken(cfg)
		if err != nil {
			return err
		}
		srv := &webServer{cfg: cfg, st: st, token: token, hub: newRemoteHub(cfg), huddles: newHuddleManager(cfg, st), klaudia: newKlaudiaManager(cfg, st)}
		srv.hub.start(context.Background())
		srv.klaudia.huddles = srv.huddles
		srv.klaudia.pushFn = func(title, body string) error {
			return srv.deliverPush(store.Session{}, title, body, "")
		}
		mux := http.NewServeMux()
		srv.routes(mux)

		ln, err := net.Listen("tcp", net.JoinHostPort(*addr, fmt.Sprint(*port)))
		if err != nil {
			return err
		}
		fmt.Printf("harness: http://%s/?t=%s\n", ln.Addr(), token)
		if n := len(srv.pushStore().list()); n > 0 {
			fmt.Printf("harness: push to %s\n", pushSummary(n))
		}

		if !*noTailscale {
			if base, off, err := tailscaleServe(*port); err != nil {
				fmt.Fprintln(os.Stderr, "harness: tailscale serve:", err)
			} else {
				fmt.Printf("harness: %s/?t=%s  (tailnet)\n", base, token)
				defer off()
			}
		}

		if !*noNotify {
			go srv.watch()
			go srv.klaudia.runReminders(context.Background())
		}
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
		errs := make(chan error, 1)
		go func() { errs <- http.Serve(ln, mux) }()
		select {
		case err := <-errs:
			return err
		case <-stop:
			return nil
		}
	})
}

// tailscaleServe publishes the local port on the tailnet and returns its
// base URL and how to take it down again. With HTTPS certificates enabled
// for the tailnet it serves https://<machine>.<tailnet>.ts.net (port 443):
// the native app needs TLS (iOS ATS), and so do the browser's microphone
// and push APIs. Without them it falls back to plain http on the port.
func tailscaleServe(port int) (string, func(), error) {
	bin, err := tailscaleBin()
	if err != nil {
		return "", nil, err
	}
	raw, err := exec.Command(bin, "status", "--json").Output()
	if err != nil {
		return "", nil, err
	}
	var st struct {
		Self        struct{ DNSName string }
		CertDomains []string
	}
	json.Unmarshal(raw, &st)
	host := strings.TrimSuffix(st.Self.DNSName, ".")

	flag, base := fmt.Sprintf("--http=%d", port), fmt.Sprintf("http://%s:%d", host, port)
	if len(st.CertDomains) > 0 {
		flag, base = "--https=443", "https://"+host
	}
	target := fmt.Sprintf("http://127.0.0.1:%d", port)
	if out, err := exec.Command(bin, "serve", "--bg", flag, target).CombinedOutput(); err != nil {
		return "", nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return base, func() { exec.Command(bin, "serve", "--bg", flag, "off").Run() }, nil
}

func tailscaleBin() (string, error) {
	for _, bin := range []string{"tailscale", "/Applications/Tailscale.app/Contents/MacOS/Tailscale"} {
		if path, err := exec.LookPath(bin); err == nil {
			return path, nil
		}
	}
	return "", errors.New("tailscale not found")
}

type webServer struct {
	cfg   *config.Config
	st    *store.Store
	token string
	hub   *remoteHub // sessions of the remote hosts; nil without any

	huddles *huddleManager  // voice calls; nil outside serve
	klaudia *klaudiaManager // the desk voice assistant; nil outside serve

	pushOnce gosync.Once
	push     *pushTokens

	readMu gosync.Mutex // guards read-state.json

	lastInput gosync.Map // pane → time of the last remote input (see paneEvery)

	// focusFn shows a session in the terminal (POST …/focus); tests inject
	// one, nil means focusSession.
	focusFn func(*config.Config, *store.Store, store.Session) error

	promptMu  gosync.Mutex                      // guards prompts and serialises answers
	prompts   map[string]promptMemo             // by session id, see answer.go
	captureFn func(pane string) (string, error) // tests; nil means tmux
	pressFn   func(pane, key string) error      // tests; nil means tmux
}

// paneEvery is how often a pane is re-captured for a phone watching it:
// fast right after remote input (scrolling, typing), so the screen follows
// the finger, and slower otherwise.
func (s *webServer) paneEvery(pane string) func() time.Duration {
	return func() time.Duration {
		if t, ok := s.lastInput.Load(pane); ok {
			switch since := time.Since(t.(time.Time)); {
			case since < 1500*time.Millisecond: // mid-drag: small corrections
				return 50 * time.Millisecond
			case since < 3*time.Second:
				return 120 * time.Millisecond
			}
		}
		return 350 * time.Millisecond
	}
}

func (s *webServer) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("GET /s/{id}", s.page) // one session, its own page
	mux.HandleFunc("GET /board", s.boardPage)
	mux.Handle("GET /api/panes", s.auth(s.panesStream))
	mux.Handle("GET /api/links", s.auth(s.links))
	mux.Handle("GET /api/vercel", s.auth(s.vercel))
	mux.Handle("GET /api/system", s.auth(s.system))
	mux.Handle("GET /api/state", s.auth(s.state))
	mux.Handle("GET /api/events", s.auth(s.events))
	// Per-session calls go through sess: a remote id is passed on to its host.
	mux.Handle("GET /api/sessions/{id}/messages", s.sess(s.messages))
	mux.Handle("GET /api/sessions/{id}/stream", s.sess(s.messageStream))
	mux.Handle("GET /api/sessions/{id}/pane", s.sess(s.paneStream))
	mux.Handle("GET /api/sessions/{id}/scrollback", s.sess(s.scrollback))
	mux.Handle("POST /api/sessions/{id}/scroll", s.sess(s.scroll))
	mux.Handle("POST /api/sessions/{id}/upload", s.sess(s.upload))
	mux.Handle("POST /api/sessions/{id}/send", s.sess(s.send))
	mux.Handle("POST /api/sessions/{id}/keys", s.sess(s.liveKeys))
	mux.Handle("POST /api/sessions/{id}/archive", s.sess(s.archiveSession))
	mux.Handle("POST /api/sessions/{id}/resume", s.sess(s.resume))
	mux.Handle("POST /api/sessions/{id}/focus", s.auth(s.focus))
	mux.Handle("POST /api/new", s.auth(s.newSession))
	mux.Handle("POST /api/sessions/{id}/read", s.sess(s.markRead(false)))
	mux.Handle("POST /api/sessions/{id}/unread", s.sess(s.markRead(true)))
	if s.huddles != nil {
		s.huddleRoutes(mux)
	}
	if s.klaudia != nil {
		s.klaudiaRoutes(mux)
	}
	mux.Handle("POST /api/push/register", s.auth(s.pushRegister))
	mux.Handle("POST /api/push/unregister", s.auth(s.pushUnregister))
	mux.Handle(diffboardPrefix+"/", s.diffboardProxy())
	mux.Handle(diffboardPrefix, s.diffboardProxy())
}

// auth: the tailnet already limits who can reach us; the token is the
// second lock, so a stray tab or another device on the tailnet cannot
// drive Claude sessions.
func (s *webServer) auth(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if given == "" {
			given = r.URL.Query().Get("t")
		}
		if subtle.ConstantTimeCompare([]byte(given), []byte(s.token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	})
}

func (s *webServer) page(w http.ResponseWriter, r *http.Request) {
	page, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(page)
}

// ---- state ----

type webSession struct {
	ID        string `json:"id"`
	Profile   string `json:"profile"`
	Status    string `json:"status"`
	Detail    string `json:"detail,omitempty"`
	Label     string `json:"label"`
	Dir       string `json:"dir"`
	Snippet   string `json:"snippet,omitempty"`
	Age       string `json:"age"`
	Section   string `json:"section"`
	Number    int    `json:"number,omitempty"`
	Shown     bool   `json:"shown"`
	Running   bool   `json:"running"` // has a live harness pane to type into
	Resumable bool   `json:"resumable"`
	Unread    bool   `json:"unread"`        // news since you last opened it (see read.go)
	Say       string `json:"say,omitempty"` // one plain sentence for the 8-bit board (sayFor)
	PR        int    `json:"pr,omitempty"`  // pull request number from the name or last message
	// Host names the remote a session runs on ("" for this machine); its
	// id is then "<host>:<id there>" and its profile is the host's name.
	Host  string `json:"host,omitempty"`
	Since int64  `json:"since,omitempty"` // unix time the status began (what age counts from)
}

type webState struct {
	Sessions []webSession `json:"sessions"`
	Dirs     []string     `json:"dirs"`     // known project directories, for a new session
	Profiles []webProfile `json:"profiles"` // display order, "other" last
	Unread   int          `json:"unread"`   // live sessions with news, for the icon badge
	Remotes  []webRemote  `json:"remotes,omitempty"`
}

// webRemote is a configured remote host and whether it answers.
type webRemote struct {
	Name  string `json:"name"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

type webProfile struct {
	Name  string   `json:"name"`
	Roots []string `json:"roots"`
}

// profiles lists the configured profiles with their roots, so a client can
// group sessions by them and say where each one lives.
func (s *webServer) profiles() []webProfile {
	var out []webProfile
	for _, name := range s.cfg.ProfileNames() {
		p := webProfile{Name: name, Roots: []string{}}
		for _, r := range s.cfg.Profiles[name].Roots {
			p.Roots = append(p.Roots, collapseHome(r))
		}
		out = append(out, p)
	}
	// A remote is a group of its own, named like the host.
	for _, c := range s.hubClients() {
		out = append(out, webProfile{Name: c.name, Roots: []string{}})
	}
	return append(out, webProfile{Name: "other", Roots: []string{}})
}

func (s *webServer) snapshot() (webState, error) {
	if err := sync(s.st); err != nil {
		return webState{}, err
	}
	all, err := s.st.List()
	if err != nil {
		return webState{}, err
	}
	now := time.Now()
	numbers := map[string]int{}
	for i, x := range switchOrder(all, now) {
		if i < 9 {
			numbers[x.ID] = i + 1
		}
	}
	shown := ""
	if sb := tmux.Sidebar(); sb != "" {
		shown = tmux.Shown(sb)
	}
	panes := tmux.Panes()
	s.readMu.Lock()
	rs := s.loadRead()
	s.readMu.Unlock()

	out := webState{Profiles: s.profiles()}
	seen := map[string]bool{}
	for _, t := range []tab{tabSessions, tabArchived} {
		for _, sec := range sections(all, t, true, now) {
			for _, x := range sec.sessions {
				_, live := panes[x.TmuxPane]
				out.Sessions = append(out.Sessions, webSession{
					ID: x.ID, Profile: x.Profile, Status: x.Status, Detail: x.Detail,
					Label: label(x), Dir: collapseHome(x.Cwd), Snippet: snippet(x),
					Age: ago(x.StatusSince), Section: sec.title, Number: numbers[x.ID],
					Shown: x.TmuxPane != "" && x.TmuxPane == shown, Running: live,
					Resumable: !x.Live() && hasTranscript(x),
					Unread:    rs.unread(x),
					Say:       sayFor(x), PR: prNumber(x),
					Since: x.StatusSince.Unix(),
				})
				if x.Live() && rs.unread(x) {
					out.Unread++
				}
			}
		}
		for _, x := range all { // directories of every session, newest first
			if d := collapseHome(x.Cwd); x.Cwd != "" && !seen[d] {
				seen[d] = true
				out.Dirs = append(out.Dirs, d)
			}
		}
	}
	s.addRemotes(&out)
	return out, nil
}

func (s *webServer) state(w http.ResponseWriter, r *http.Request) {
	st, err := s.snapshot()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, st)
}

// events streams the state whenever it changes, so a phone shows the same
// statuses as the sidebar without polling.
func (s *webServer) events(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	last, lastSend := "", time.Time{}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
		stamp := stateStamp(s.cfg.Home) + s.hub.stamp()
		if stamp == last && time.Since(lastSend) < 5*time.Second {
			continue
		}
		last, lastSend = stamp, time.Now()
		st, err := s.snapshot()
		if err != nil {
			continue
		}
		data, _ := json.Marshal(st)
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}
}

func (s *webServer) messages(w http.ResponseWriter, r *http.Request) {
	se, err := s.st.Find(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	msgs, err := transcript.Tail(se.TranscriptPath, 30)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"label": label(se), "status": se.Status, "detail": se.Detail, "messages": msgs})
}

// messageStream pushes the conversation as it grows: Claude Code appends
// to the transcript per block (a paragraph, a tool call), so a phone sees
// each answer within a second of it being written, without reloading.
func (s *webServer) messageStream(w http.ResponseWriter, r *http.Request) {
	se, err := s.st.Find(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	s.stream(w, r, func() time.Duration { return 400 * time.Millisecond }, func() (string, any) {
		fi, err := os.Stat(se.TranscriptPath)
		if err != nil {
			return "", nil
		}
		version := fmt.Sprintf("%d/%d", fi.ModTime().UnixNano(), fi.Size())
		msgs, err := transcript.Tail(se.TranscriptPath, 30)
		if err != nil {
			return "", nil
		}
		return version, map[string]any{"messages": msgs}
	})
}

// paneStream mirrors the tmux pane a few times a second: the terminal as
// it is, spinner and tool output included, for watching a session work.
func (s *webServer) paneStream(w http.ResponseWriter, r *http.Request) {
	se, err := s.st.Find(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if se.TmuxPane == "" {
		http.Error(w, "session is not running in harness", http.StatusConflict)
		return
	}
	// The page renders HTML; the native app draws styled segments itself.
	spans := r.URL.Query().Get("format") == "spans"
	s.stream(w, r, s.paneEvery(se.TmuxPane), func() (string, any) {
		raw, err := tmux.Capture(se.TmuxPane)
		if err != nil {
			return "", nil
		}
		if spans {
			return raw, map[string]any{"lines": ansi.Lines(raw)}
		}
		return raw, map[string]any{"html": ansi.HTML(raw)}
	})
}

// scroll moves a full-screen session like the mouse wheel on the Mac, a
// line at a time: {"lines": -3} scrolls back. Sessions with ordinary
// scrollback are scrolled on the phone instead (see scrollback).
func (s *webServer) scroll(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Lines int `json:"lines"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	se, err := s.st.Find(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if se.TmuxPane == "" || !paneExists(se.TmuxPane) {
		http.Error(w, "session is not running in harness", http.StatusConflict)
		return
	}
	s.lastInput.Store(se.TmuxPane, time.Now())
	ok, err := tmux.Wheel(se.TmuxPane, max(-maxWheel, min(body.Lines, maxWheel)))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "not a full-screen session with mouse scrolling", http.StatusConflict)
		return
	}
	writeJSON(w, map[string]string{"ok": "1"})
}

// maxWheel bounds one scroll request (wheel events sent at once).
const maxWheel = 40

// maxScrollback bounds the history a client can ask for at once.
const maxScrollback = 5000

// scrollback returns the pane's history above the visible screen, once:
// the live stream stays small (the screen only) and a phone fetches what
// is above it when scrolled to the top. ?lines=N (default 500).
func (s *webServer) scrollback(w http.ResponseWriter, r *http.Request) {
	se, err := s.st.Find(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if se.TmuxPane == "" || !paneExists(se.TmuxPane) {
		http.Error(w, "session is not running in harness", http.StatusConflict)
		return
	}
	lines, err := strconv.Atoi(r.URL.Query().Get("lines"))
	if err != nil || lines <= 0 {
		lines = 500
	}
	raw, alt, err := tmux.Scrollback(se.TmuxPane, min(lines, maxScrollback))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := ansi.Lines(raw)
	if raw == "" {
		out = [][]ansi.Seg{}
	}
	writeJSON(w, map[string]any{"lines": out, "alt": alt})
}

// stream sends payload over SSE whenever version changes; the version also
// keeps us from re-sending an unchanged screen.
func (s *webServer) stream(w http.ResponseWriter, r *http.Request, every func() time.Duration, read func() (version string, payload any)) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	last := "\x00"
	for {
		version, payload := read()
		if payload != nil && version != last {
			last = version
			data, _ := json.Marshal(payload)
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(every()):
		}
	}
}

// ---- actions ----

type sendBody struct {
	Text string `json:"text"` // typed into the session, then Enter
	Key  string `json:"key"`  // a single key instead: enter, escape, 1, 2, y…
	// Prompt: the key answers this prompt (from a notification) and no other.
	Prompt string `json:"prompt"`
}

func (s *webServer) send(w http.ResponseWriter, r *http.Request) {
	var body sendBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	se, err := s.st.Find(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if se.TmuxPane == "" || !paneExists(se.TmuxPane) {
		http.Error(w, "session is not running in harness", http.StatusConflict)
		return
	}
	s.lastInput.Store(se.TmuxPane, time.Now())
	if body.Key != "" {
		if !allowedKeys[body.Key] {
			http.Error(w, "key not allowed", http.StatusBadRequest)
			return
		}
		if body.Prompt != "" {
			err = s.answerPrompt(se.ID, body.Prompt, body.Key)
		} else {
			err = tmux.SendKey(se.TmuxPane, body.Key)
		}
	} else if strings.TrimSpace(body.Text) != "" {
		err = tmux.SendText(se.TmuxPane, body.Text)
	}
	if errors.Is(err, errPromptGone) {
		s.logAction(r, "late answer %s to %s refused", body.Key, short(se.ID))
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.logAction(r, "send %s to %s", cmp(body.Key, "text"), short(se.ID))
	writeJSON(w, map[string]string{"ok": "1"})
}

// allowedKeys keeps the remote to answering prompts: no arbitrary key
// sequences, and nothing that could drive a shell.
var allowedKeys = map[string]bool{
	"Enter": true, "Escape": true, "1": true, "2": true, "3": true,
	"y": true, "n": true, "Up": true, "Down": true, "Tab": true,
	"PageUp": true, "PageDown": true, // scroll a full-screen session
}

func (s *webServer) archiveSession(w http.ResponseWriter, r *http.Request) {
	se, err := s.st.Find(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err := archive(s.st, se, r.URL.Query().Get("force") == "1"); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.logAction(r, "archive %s", short(se.ID))
	writeJSON(w, map[string]string{"ok": "1"})
}

// focus switches the harness terminal to the session's pane, as ⌘[ ⌘] do:
// the board's click on a character on a desktop lands here.
func (s *webServer) focus(w http.ResponseWriter, r *http.Request) {
	if isRemoteID(r.PathValue("id")) {
		s.focusRemote(w, r)
		return
	}
	se, err := s.st.Find(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	fn := s.focusFn
	if fn == nil {
		fn = focusSession
	}
	if err := fn(s.cfg, s.st, se); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.logAction(r, "focus %s", short(se.ID))
	writeJSON(w, map[string]string{"ok": "1"})
}

func (s *webServer) resume(w http.ResponseWriter, r *http.Request) {
	se, err := s.st.Find(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err := sync(s.st); err == nil {
		se, _ = s.st.Find(se.ID)
	}
	pane, err := resumeSession(s.cfg, s.st, se)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	tmux.FitToSlot(pane, s.cfg.SidebarWidth)
	s.logAction(r, "resume %s", short(se.ID))
	writeJSON(w, map[string]string{"ok": "1"})
}

func (s *webServer) newSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Dir  string `json:"dir"`
		Host string `json:"host"` // a remote to start it on; "" is this machine
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.Host != "" {
		s.newRemoteSession(w, r, body.Host, body.Dir)
		return
	}
	dir := resolveDir(body.Dir)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		http.Error(w, "not a directory: "+body.Dir, http.StatusBadRequest)
		return
	}
	pane, prof, err := newSession(s.cfg, s.st, dir, "", "", nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	tmux.FitToSlot(pane, s.cfg.SidebarWidth)
	s.logAction(r, "new session in %s [%s]", dir, prof.Name)
	writeJSON(w, map[string]string{"ok": "1"})
}

// maxUpload bounds a picture sent from the phone.
const maxUpload = 25 << 20

// upload takes a photo or screenshot from the phone, saves it under
// ~/.harness/uploads and hands the session its path — which is how Claude
// Code reads images. Any note travels with it in the same message.
func (s *webServer) upload(w http.ResponseWriter, r *http.Request) {
	se, err := s.st.Find(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if se.TmuxPane == "" || !paneExists(se.TmuxPane) {
		http.Error(w, "session is not running in harness", http.StatusConflict)
		return
	}
	if err := r.ParseMultipartForm(maxUpload); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	file, head, err := r.FormFile("file")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()

	dir := filepath.Join(s.cfg.Home, "uploads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// The name comes from a phone: keep only a sane base name.
	name := filepath.Base(filepath.Clean(head.Filename))
	if name == "." || name == string(filepath.Separator) || name == "" {
		name = "upload"
	}
	path := filepath.Join(dir, time.Now().Format("20060102-150405")+"-"+name)
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := io.Copy(dst, http.MaxBytesReader(w, file, maxUpload)); err != nil {
		dst.Close()
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	dst.Close()

	text := path
	if note := strings.TrimSpace(r.FormValue("text")); note != "" {
		text += " " + note
	}
	if err := tmux.SendText(se.TmuxPane, text); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.logAction(r, "upload %s to %s", name, short(se.ID))
	writeJSON(w, map[string]string{"ok": "1", "path": path})
}

// ---- notifications ----

// watch turns status changes into notifications: a session waiting for an
// answer, or one that just finished its turn.
func (s *webServer) watch() {
	was := map[string]string{}
	first := true
	for ; ; time.Sleep(time.Second) {
		all, err := s.st.List()
		if err != nil {
			continue
		}
		for _, x := range all {
			prev, known := was[x.ID], was[x.ID] != ""
			was[x.ID] = x.Status
			if first || !known || prev == x.Status {
				continue
			}
			if s.klaudia != nil {
				s.klaudia.sessionEvent(x, prev)
			}
			switch {
			case x.Status == store.Waiting:
				x, body := s.promptPush(x)
				s.notify(x, "⏸ "+label(x)+" is waiting", body)
			case x.Status == store.Idle && prev == store.Working:
				s.notify(x, "✅ "+label(x)+" finished", firstLine(x.LastMessage))
			}
		}
		first = false
	}
}

func (s *webServer) notify(se store.Session, title, body string) {
	s.sendPush(se, title, body)
	if s.cfg.NotifyCommand == "" {
		return
	}
	msg := title
	if body != "" {
		msg += "\n" + trim(body, 300)
	}
	if s.cfg.WebURL != "" {
		msg += "\n" + strings.TrimRight(s.cfg.WebURL, "/") + "/s/" + url.PathEscape(se.ID) +
			"?t=" + url.QueryEscape(s.token)
	}
	cmd := exec.Command("sh", "-c", s.cfg.NotifyCommand)
	cmd.Env = append(os.Environ(), "HARNESS_MESSAGE="+msg, "HARNESS_SESSION="+se.ID, "HARNESS_STATUS="+se.Status)
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Printf("notify: %v: %s", err, strings.TrimSpace(string(out)))
	}
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (s *webServer) logAction(r *http.Request, format string, a ...any) {
	log.Printf("%s: %s", r.RemoteAddr, fmt.Sprintf(format, a...))
}

// trim shortens a notification body to n runes.
func trim(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func cmp(a, fallback string) string {
	if a != "" {
		return a
	}
	return fallback
}

// webToken reads (or creates) the shared secret every API call carries.
func webToken(cfg *config.Config) (string, error) {
	path := filepath.Join(cfg.Home, "web-token")
	if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
		return strings.TrimSpace(string(b)), nil
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	return token, os.WriteFile(path, []byte(token+"\n"), 0o600)
}
