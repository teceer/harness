package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	gosync "sync"
	"time"

	"github.com/teceer/harness/internal/config"
)

// haClient talks to Home Assistant's REST API for Klaudia.
type haClient struct {
	url, tokenFile string
	http           *http.Client

	mu     gosync.Mutex
	states []haState
	at     time.Time
	n      int
}

type haState struct {
	EntityID   string         `json:"entity_id"`
	State      string         `json:"state"`
	Attributes map[string]any `json:"attributes"`
}

func newHAClient(k config.Klaudia) *haClient {
	return &haClient{url: strings.TrimRight(k.HAURL, "/"), tokenFile: k.HATokenFile, http: &http.Client{Timeout: 8 * time.Second}}
}

func (h *haClient) do(method, path string, body any, out any) error {
	if h.url == "" {
		return errors.New("Home Assistant nie jest skonfigurowany ([klaudia] ha_url)")
	}
	tok, err := os.ReadFile(h.tokenFile)
	if err != nil {
		return errors.New("brak tokenu Home Assistanta w " + h.tokenFile)
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.url+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	req.Header.Set("Content-Type", "application/json")
	res, err := h.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if res.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", res.StatusCode, trim(oneLine(string(b)), 200))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// allStates is cached for a few seconds: finding a device and acting on
// it come in quick succession.
func (h *haClient) allStates() ([]haState, error) {
	h.mu.Lock()
	if time.Since(h.at) < 5*time.Second && h.states != nil {
		s := h.states
		h.mu.Unlock()
		return s, nil
	}
	h.mu.Unlock()
	var s []haState
	if err := h.do("GET", "/api/states", nil, &s); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.states, h.at = s, time.Now()
	h.mu.Unlock()
	return s, nil
}

// boringDomains are left out of search results: configuration knobs of
// the controllers, not things a person asks about.
var boringDomains = map[string]bool{"number": true, "button": true, "select": true, "time": true, "update": true,
	"automation": true, "script": true, "zone": true, "sun": true, "tts": true, "event": true, "conversation": true, "stt": true, "wake_word": true}

func (h *haClient) find(query string) string {
	states, err := h.allStates()
	if err != nil {
		return "Home Assistant nie odpowiada: " + err.Error()
	}
	words := strings.Fields(fold(query))
	type hit struct {
		s     haState
		score int
	}
	var hits []hit
	for _, s := range states {
		domain := strings.SplitN(s.EntityID, ".", 2)[0]
		name, _ := s.Attributes["friendly_name"].(string)
		hay := fold(s.EntityID + " " + name)
		score := 0
		for _, w := range words {
			if strings.Contains(hay, w) {
				score += 2
			} else if len(w) > 4 && strings.Contains(hay, w[:len(w)-2]) { // Polish endings: łazience/łazienka
				score++
			}
		}
		if score == 0 && len(words) > 0 {
			continue
		}
		if boringDomains[domain] && !strings.Contains(fold(query), domain) {
			continue
		}
		switch domain {
		case "light", "media_player", "climate", "cover", "fan", "scene":
			score++
		}
		hits = append(hits, hit{s, score})
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	if len(hits) == 0 {
		return "Nic nie pasuje do „" + query + "”."
	}
	if len(hits) > 20 {
		hits = hits[:20]
	}
	var b strings.Builder
	for _, x := range hits {
		name, _ := x.s.Attributes["friendly_name"].(string)
		unit, _ := x.s.Attributes["unit_of_measurement"].(string)
		fmt.Fprintf(&b, "%s (%s): %s%s", x.s.EntityID, name, x.s.State, unit)
		if bri, ok := x.s.Attributes["brightness"].(float64); ok && x.s.State == "on" {
			fmt.Fprintf(&b, ", jasność %d%%", int(bri/255*100+0.5))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func (h *haClient) call(service string, data map[string]any) error {
	parts := strings.SplitN(service, ".", 2)
	if len(parts) != 2 {
		return errors.New("usługa musi mieć postać domena.usługa")
	}
	h.mu.Lock()
	h.at = time.Time{} // states change: next find reads them again
	h.mu.Unlock()
	return h.do("POST", "/api/services/"+parts[0]+"/"+parts[1], data, nil)
}

// snapshot saves the entities' current state as a scene; turning that
// scene on puts them back.
func (h *haClient) snapshot(ids []string) (string, error) {
	h.mu.Lock()
	h.n++
	id := fmt.Sprintf("klaudia_cofnij_%d_%d", time.Now().Unix()%100000, h.n)
	h.mu.Unlock()
	if err := h.do("POST", "/api/services/scene/create", map[string]any{"scene_id": id, "snapshot_entities": ids}, nil); err != nil {
		return "", err
	}
	return "scene." + id, nil
}

// isOn reads a presence-like entity: on, home, detected, occupied and true
// mean the user is there.
func (h *haClient) isOn(entity string) (bool, error) {
	states, err := h.allStates()
	if err != nil {
		return false, err
	}
	for _, s := range states {
		if s.EntityID == entity {
			switch strings.ToLower(s.State) {
			case "on", "home", "detected", "occupied", "true", "present":
				return true, nil
			case "unavailable", "unknown":
				return false, fmt.Errorf("%s is %s", entity, s.State)
			}
			return false, nil
		}
	}
	return false, fmt.Errorf("no entity %s", entity)
}
