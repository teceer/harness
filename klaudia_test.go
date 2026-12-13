package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJournalUndoOrderAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	j := openJournal(path)
	j.add("home_do", "światło salon", undoStep{Kind: "scene", Scene: "scene.a"})
	j.add("session_send", "wiadomość", undoStep{Kind: "none"})
	j.add("session_new", "monitory", undoStep{Kind: "archive", Pane: "%1"})

	got := j.takeUndoable(5)
	if len(got) != 2 || got[0].Action != "session_new" || got[1].Action != "home_do" {
		t.Fatalf("undo order: %+v", got)
	}
	if again := j.takeUndoable(5); len(again) != 0 {
		t.Fatalf("undone twice: %+v", again)
	}

	// The file is written in the background; wait for it.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if re := openJournal(path); len(re.entries) == 3 && re.entries[0].Undone && re.entries[2].Undone {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("journal not persisted with undone marks")
}

func TestJournalAddDoesNotBlock(t *testing.T) {
	j := openJournal(filepath.Join(t.TempDir(), "j.jsonl"))
	start := time.Now()
	for i := 0; i < 400; i++ {
		j.add("home_do", "x", undoStep{Kind: "none"})
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("400 adds took %v; recording must not wait for the disk", d)
	}
}

func TestFoldMatchesPolishSpeech(t *testing.T) {
	if fold("Łazienka-Światło") != "lazienka swiatlo" {
		t.Fatalf("fold: %q", fold("Łazienka-Światło"))
	}
	if !strings.Contains(fold("teceer · Ukrywanie menubaru na monitorze OLED"), fold("monitorze")) {
		t.Fatal("fold contains")
	}
}

func TestSplitLinesCapsCard(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 30; i++ {
		b.WriteString("wiersz | 1\n\n")
	}
	if n := len(splitLines(b.String())); n != 14 {
		t.Fatalf("card lines: %d", n)
	}
}

func TestKickoffPassesQueuedMessages(t *testing.T) {
	k := kickoffText([]string{"[ORKIESTRATOR] gotowe"}, true)
	if !strings.Contains(k, "gotowe") {
		t.Fatal(k)
	}
}
