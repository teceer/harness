package main

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/teceer/harness/internal/store"
	"github.com/teceer/harness/internal/tmux"
)

// Answers from a notification. The push carries the id of the prompt it was
// sent for (store.Prompt) and the app returns it with the key. The key is
// pressed only if the session still waits for that very prompt: by the id
// the hooks keep, and by what the terminal shows, because hooks do not see
// a dialog being closed, only the tool that follows it.

// errPromptGone is shown on the phone.
var errPromptGone = errors.New("Sesja poszła już dalej, więc odpowiedź nie została wysłana.")

// promptMemo is what serve remembers about a session's prompt.
type promptMemo struct {
	id       string
	dialog   []string // the options on screen when the push went out, if any
	answered bool
}

func (s *webServer) capture(pane string) (string, error) {
	if s.captureFn != nil {
		return s.captureFn(pane)
	}
	return tmux.CapturePlain(pane)
}

func (s *webServer) pressKey(pane, key string) error {
	if s.pressFn != nil {
		return s.pressFn(pane, key)
	}
	return tmux.SendKey(pane, key)
}

// promptPush prepares a waiting session's notification: the question with
// its answers in words when they are known and on screen, the hook's
// message otherwise.
func (s *webServer) promptPush(se store.Session) (store.Session, string) {
	if se.Prompt.ID == "" || se.TmuxPane == "" {
		return se, se.Detail
	}
	screen, err := s.capture(se.TmuxPane)
	if err != nil {
		screen = ""
	}
	if len(se.Prompt.Options) > 0 && !showsOptions(screen, se.Prompt.Options) {
		// Another dialog covers the question (a background agent asking for a
		// permission): do not describe one and answer the other.
		se.Prompt.Text, se.Prompt.Options = "", nil
	}
	s.promptMu.Lock()
	if s.prompts == nil {
		s.prompts = map[string]promptMemo{}
	}
	if s.prompts[se.ID].id != se.Prompt.ID {
		s.prompts[se.ID] = promptMemo{id: se.Prompt.ID}
	}
	m := s.prompts[se.ID]
	m.dialog = dialogOptions(screen)
	s.prompts[se.ID] = m
	s.promptMu.Unlock()
	return se, promptBody(se)
}

// answerPrompt presses key if session id still waits for prompt.
func (s *webServer) answerPrompt(id, prompt, key string) error {
	// Held until the key is out: a second tap must see the first one.
	s.promptMu.Lock()
	defer s.promptMu.Unlock()

	se, err := s.st.Find(id)
	if err != nil {
		return err
	}
	if !se.Live() || se.TmuxPane == "" || se.Prompt.ID != prompt {
		return errPromptGone
	}
	memo := s.prompts[se.ID]
	if memo.id != prompt {
		memo = promptMemo{id: prompt} // serve restarted since the push
	}
	if memo.answered {
		return errPromptGone
	}
	screen, err := s.capture(se.TmuxPane)
	if err != nil {
		return err
	}
	if len(memo.dialog) > 0 {
		if !slices.Equal(memo.dialog, dialogOptions(screen)) {
			return errPromptGone
		}
	} else if len(se.Prompt.Options) > 0 && !showsOptions(screen, se.Prompt.Options) {
		return errPromptGone
	}
	if err := s.pressKey(se.TmuxPane, key); err != nil {
		return err
	}
	memo.answered = true
	if s.prompts == nil {
		s.prompts = map[string]promptMemo{}
	}
	s.prompts[se.ID] = memo
	return nil
}

const (
	maxBody  = 300 // what deliverPush lets through
	maxLabel = 60
)

// promptBody is the text of a waiting notification. The question gives way
// to the answers when both do not fit.
func promptBody(se store.Session) string {
	if len(se.Prompt.Options) == 0 {
		return se.Detail
	}
	var answers strings.Builder
	for i, o := range se.Prompt.Options {
		fmt.Fprintf(&answers, "\n%d. %s", i+1, trim(strings.Join(strings.Fields(o), " "), maxLabel))
	}
	room := maxBody - len([]rune(answers.String())) - 1 // 1: the ellipsis
	return trim(strings.Join(strings.Fields(se.Prompt.Text), " "), room) + answers.String()
}

var optionLine = regexp.MustCompile(`^[\s│❯>]*([1-9])\.\s+(\S.*?)[\s│]*$`)

// dialogOptions returns the last numbered list on the screen: the options
// of the dialog that is open, as Claude Code draws them.
func dialogOptions(screen string) []string {
	var out []string
	for _, line := range strings.Split(screen, "\n") {
		m := optionLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		if n == 1 {
			out = nil
		}
		if n == len(out)+1 {
			out = append(out, m[2])
		}
	}
	return out
}

// showsOptions reports whether the open dialog offers exactly these answers
// first, in order. Labels may be wrapped, so the first line has to match.
func showsOptions(screen string, options []string) bool {
	shown := dialogOptions(screen)
	if len(shown) < len(options) {
		return false
	}
	for i, o := range options {
		if !strings.HasPrefix(squeeze(o), squeeze(shown[i])) {
			return false
		}
	}
	return true
}

// squeeze drops white space, which wrapping and drawing change.
func squeeze(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}
