package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
)

// Do not disturb: Klaudia does not speak up by herself on the Mac. Messages
// meant for the user go to the phone as when they are away, session notices
// stay with the push watch already sends, and nothing wakes the desk client.
// Waking her by hand still works, and she then says what was queued.
// The state survives restarts as the file ~/.harness/klaudia-dnd.

func (k *klaudiaManager) dndPath() string { return filepath.Join(k.cfg.Home, "klaudia-dnd") }

func (k *klaudiaManager) loadDND() {
	_, err := os.Stat(k.dndPath())
	k.mu.Lock()
	k.dnd = err == nil
	k.mu.Unlock()
}

func (k *klaudiaManager) quiet() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.dnd
}

func (k *klaudiaManager) setDND(on bool) error {
	var err error
	if on {
		err = os.WriteFile(k.dndPath(), []byte("on\n"), 0o600)
	} else if err = os.Remove(k.dndPath()); os.IsNotExist(err) {
		err = nil
	}
	if err != nil {
		return err
	}
	k.mu.Lock()
	k.dnd = on
	k.mu.Unlock()
	log.Printf("klaudia: do not disturb %v", on)
	k.broadcast(map[string]any{"type": "dnd", "on": on})
	return nil
}

func (s *webServer) klaudiaDND(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var body struct {
			On bool `json:"on"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body) != nil {
			jsonError(w, http.StatusBadRequest, `{"on": true|false} required`)
			return
		}
		if err := s.klaudia.setDND(body.On); err != nil {
			jsonError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.logAction(r, "klaudia: do not disturb %v", body.On)
	}
	writeJSON(w, map[string]bool{"on": s.klaudia.quiet()})
}
