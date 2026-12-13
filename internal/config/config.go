// Package config loads ~/.harness/config.toml: profiles (company/account
// groupings) and tmux settings. A default file is written on first use.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

type Profile struct {
	Name  string            `toml:"-"`
	Roots []string          `toml:"roots"`
	Env   map[string]string `toml:"env"`
}

// ConfigDir is the CLAUDE_CONFIG_DIR this profile's sessions run with.
// An empty env entry means Claude's own default (~/.claude).
func (p Profile) ConfigDir() string {
	if d := p.Env["CLAUDE_CONFIG_DIR"]; d != "" {
		return d
	}
	return DefaultClaudeDir()
}

// Remote is another machine running `harness serve`; its sessions are
// listed next to the local ones and driven through its API.
type Remote struct {
	Name string `toml:"-"`
	// URL is how its `harness serve` is reached, e.g. https://box.tailnet.ts.net.
	URL string `toml:"url"`
	// Token is its web-token; empty means it shares the local one.
	Token string `toml:"token"`
}

// remoteNameRe keeps remote names usable inside session ids ("name:id"),
// URLs and tmux window names.
var remoteNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Validate reports a remote that cannot be used. Load keeps such entries
// (a typo must not break hooks or local commands); callers show the error
// where the remote's sessions would be.
func (r Remote) Validate() error {
	if !remoteNameRe.MatchString(r.Name) {
		return fmt.Errorf("remote name %q: use letters, digits, '.', '_' and '-'", r.Name)
	}
	u, err := url.Parse(r.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("remote %s: url must be http(s)://host[:port], got %q", r.Name, r.URL)
	}
	return nil
}

type Config struct {
	// Claude is the claude binary; resolved from PATH when empty.
	Claude       string `toml:"claude"`
	TmuxSession  string `toml:"tmux_session"`
	IdleArchive  string `toml:"idle_archive"`
	SidebarWidth int    `toml:"sidebar_width"`
	// ChangesWidth is the width of the git changes pane (⌘⇧G).
	ChangesWidth int `toml:"changes_width"`
	// NotifyCommand is run (via sh) when a session starts waiting for an
	// answer or finishes a turn, with the text in $HARNESS_MESSAGE.
	NotifyCommand string `toml:"notify_command"`
	// WebURL is how `harness serve` is reached, for links in notifications.
	WebURL   string             `toml:"web_url"`
	Profiles map[string]Profile `toml:"profiles"`
	// Remotes are other machines running `harness serve`, by name.
	Remotes map[string]Remote `toml:"remotes"`
	// Huddle is the voice call between an agent and the phone.
	Huddle Huddle `toml:"huddle"`
	// Klaudia is the voice assistant on the desk: it oversees the sessions,
	// delegates to an orchestrator session and drives Home Assistant.
	Klaudia Klaudia `toml:"klaudia"`

	Home string `toml:"-"`
}

// Klaudia configures the desk voice assistant. Its voice model and key
// come from [huddle]; only the voice can differ.
type Klaudia struct {
	// Dir is where the orchestrator session runs (its CLAUDE.md says what
	// it is), default ~/teceer/klaudia.
	Dir   string `toml:"dir"`
	Voice string `toml:"voice"` // prebuilt voice, default Kore
	// Home Assistant: base URL and a file with a long-lived access token.
	HAURL       string `toml:"ha_url"`
	HATokenFile string `toml:"ha_token_file"`
	// AnnounceAgents makes Klaudia say on her own when a session finishes
	// its turn or starts waiting for the user (default true). Notices that
	// come within AnnounceDelay seconds (default 20) are said together.
	AnnounceAgents *bool `toml:"announce_agents"`
	AnnounceDelay  int   `toml:"announce_delay"`
	// PresenceEntity is a Home Assistant entity (e.g. a presence sensor at
	// the desk) that says whether the user is there; without it, the user
	// is there while the Mac client is connected.
	PresenceEntity string `toml:"presence_entity"`
	// AwayAfter is how many minutes a message may wait unheard (Klaudia
	// woke, nobody listened) before it goes to the phone (default 5).
	AwayAfter int `toml:"away_after"`
}

// Announce reports whether Klaudia announces session events by herself.
func (k Klaudia) Announce() bool { return k.AnnounceAgents == nil || *k.AnnounceAgents }

// Huddle configures voice calls: the agent rings the phone (CallKit over an
// APNs VoIP push) or the user calls a session, and a realtime voice model
// talks on the agent's behalf.
type Huddle struct {
	// GeminiKeyFile holds the Gemini API key (default ~/.harness/gemini-key;
	// $GEMINI_API_KEY is used when the file is missing).
	GeminiKeyFile string `toml:"gemini_key_file"`
	Model         string `toml:"model"` // default gemini-3.8-live
	Voice         string `toml:"voice"` // prebuilt voice, default Puck
	// APNs token auth (.p8) for the VoIP pushes that ring the phone.
	APNsKey    string `toml:"apns_key"`
	APNsKeyID  string `toml:"apns_key_id"`
	APNsTeamID string `toml:"apns_team_id"`
	// QuietHours ("22:00-08:00") and MaxPerHour keep agents from calling
	// at night or too often; calls from the user are always allowed.
	QuietHours  string `toml:"quiet_hours"`
	MaxPerHour  int    `toml:"max_per_hour"`
	RingSeconds int    `toml:"ring_seconds"`
	// NoiseGate and BargeInGate are RMS levels (PCM16, 0-32767) below which
	// phone audio reaches the voice as silence: always, and while the voice
	// speaks (so echo, a cough or voices in the room do not interrupt it).
	NoiseGate   int `toml:"noise_gate"`
	BargeInGate int `toml:"barge_in_gate"`
}

const defaultConfig = `# harness configuration
# claude = "/Users/you/.local/bin/claude"   # default: resolved from PATH
tmux_session = "harness"
idle_archive = "45m"                        # used by 'harness gc'
sidebar_width = 42                          # columns of the 'harness ui' sidebar
changes_width = 44                          # columns of the git changes pane (⌘⇧G)

# Remote control (harness serve) and notifications. The command runs via sh
# with the text in $HARNESS_MESSAGE; it fires when a session starts waiting
# for you or finishes a turn.
# notify_command = "curl -sS -X POST ... --data-urlencode text=\"$HARNESS_MESSAGE\""
# web_url = "http://your-machine.tailnet.ts.net:7777"

# A profile groups sessions in the sidebar and decides the environment
# a new/resumed session is started with. Matching is by longest root prefix.
# Leave CLAUDE_CONFIG_DIR out for the default account (~/.claude): setting
# it explicitly makes Claude look for ~/.claude/.claude.json and re-onboard.
[profiles.personal]
roots = ["~/code"]

# A second Claude account: its own CLAUDE_CONFIG_DIR is its own login.
# [profiles.work]
# roots = ["~/work"]
# env = { CLAUDE_CONFIG_DIR = "~/.claude-work" }

# Another machine running 'harness serve': its sessions are listed here too.
# [remotes.box]
# url = "https://box.your-tailnet.ts.net"
# token = "..."                             # default: the local ~/.harness/web-token

# Voice calls (huddle): agents ring the harness app, you can call a session.
# [huddle]
# apns_key = "~/.harness/AuthKey_XXXXXXXXXX.p8"   # APNs auth key (VoIP push)
# apns_key_id = "XXXXXXXXXX"
# apns_team_id = "XXXXXXXXXX"
# quiet_hours = "22:00-08:00"                     # agents do not call then
# max_per_hour = 3
# noise_gate = 250        # phone audio quieter than this (RMS) is silence
# barge_in_gate = 900     # ...and quieter than this cannot interrupt the voice

# Klaudia, the desk voice assistant (voice and key come from [huddle]).
# [klaudia]
# ha_url = "http://homeassistant.local:8123"
# announce_agents = true                    # say when a session finishes or waits
# announce_delay = 20                       # seconds: notices within it are said together
# presence_entity = "binary_sensor.desk_presence"  # default: the Mac client is connected
# away_after = 5                            # minutes unheard before a message goes to the phone
`

// HarnessHome is where config, state and logs live (HARNESS_HOME overrides).
func HarnessHome() string {
	if h := os.Getenv("HARNESS_HOME"); h != "" {
		return h
	}
	return filepath.Join(userHome(), ".harness")
}

func DefaultClaudeDir() string { return filepath.Join(userHome(), ".claude") }

func userHome() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "/"
	}
	return h
}

// Expand resolves a leading ~ and cleans the path.
func Expand(p string) string {
	if p == "~" {
		return userHome()
	}
	if strings.HasPrefix(p, "~/") {
		p = filepath.Join(userHome(), p[2:])
	}
	return filepath.Clean(p)
}

// Load reads the config, writing the default one if it does not exist yet.
// With create=false (the hook path) a missing file just yields defaults.
func Load(create bool) (*Config, error) {
	home := HarnessHome()
	path := filepath.Join(home, "config.toml")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		data = []byte(defaultConfig)
		if create {
			if err := os.MkdirAll(home, 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(path, data, 0o644); err != nil {
				return nil, err
			}
		}
	} else if err != nil {
		return nil, err
	}

	var c Config
	if _, err := toml.Decode(string(data), &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Home = home
	if c.TmuxSession == "" {
		c.TmuxSession = "harness"
	}
	if c.SidebarWidth < 20 {
		c.SidebarWidth = 42
	}
	if c.ChangesWidth < 20 {
		c.ChangesWidth = 44
	}
	if c.IdleArchive == "" {
		c.IdleArchive = "45m"
	}
	h := &c.Huddle
	if h.GeminiKeyFile == "" {
		h.GeminiKeyFile = filepath.Join(home, "gemini-key")
	}
	h.GeminiKeyFile = Expand(h.GeminiKeyFile)
	if h.APNsKey != "" {
		h.APNsKey = Expand(h.APNsKey)
	}
	if h.Model == "" {
		h.Model = "gemini-3.8-live"
	}
	if h.Voice == "" {
		h.Voice = "Puck"
	}
	if h.MaxPerHour == 0 {
		h.MaxPerHour = 3
	}
	if h.NoiseGate <= 0 {
		h.NoiseGate = 250
	}
	if h.BargeInGate <= 0 {
		h.BargeInGate = 900
	}
	if h.RingSeconds <= 0 {
		h.RingSeconds = 45
	}
	k := &c.Klaudia
	if k.Dir == "" {
		k.Dir = "~/teceer/klaudia"
	}
	k.Dir = Expand(k.Dir)
	if k.Voice == "" {
		k.Voice = "Kore"
	}
	if k.HATokenFile == "" {
		k.HATokenFile = filepath.Join(home, "ha-token")
	}
	k.HATokenFile = Expand(k.HATokenFile)
	if k.AnnounceDelay <= 0 {
		k.AnnounceDelay = 20
	}
	if k.AwayAfter <= 0 {
		k.AwayAfter = 5
	}
	for name, p := range c.Profiles {
		p.Name = name
		for i, r := range p.Roots {
			p.Roots[i] = Expand(r)
		}
		env := make(map[string]string, len(p.Env))
		for k, v := range p.Env {
			if strings.HasPrefix(v, "~") {
				v = Expand(v)
			}
			env[k] = v
		}
		p.Env = env
		c.Profiles[name] = p
	}
	for name, r := range c.Remotes {
		r.Name = name
		r.URL = strings.TrimRight(strings.TrimSpace(r.URL), "/")
		r.Token = strings.TrimSpace(r.Token)
		c.Remotes[name] = r
	}
	return &c, nil
}

func (c *Config) StatePath() string { return filepath.Join(c.Home, "state.db") }
func (c *Config) LogPath() string   { return filepath.Join(c.Home, "hook.log") }

// ProfileFor picks the profile whose root is the longest prefix of cwd;
// failing that, the only profile using the given Claude config dir.
func (c *Config) ProfileFor(cwd, claudeDir string) (Profile, bool) {
	cwd = filepath.Clean(cwd)
	best, bestLen := Profile{}, -1
	for _, p := range c.Profiles {
		for _, r := range p.Roots {
			if (cwd == r || strings.HasPrefix(cwd, r+string(filepath.Separator))) && len(r) > bestLen {
				best, bestLen = p, len(r)
			}
		}
	}
	if bestLen >= 0 {
		return best, true
	}
	if claudeDir != "" {
		var match []Profile
		for _, p := range c.Profiles {
			if p.ConfigDir() == filepath.Clean(claudeDir) {
				match = append(match, p)
			}
		}
		if len(match) == 1 {
			return match[0], true
		}
	}
	return Profile{Name: "other"}, false
}

func (c *Config) ProfileNames() []string {
	names := make([]string, 0, len(c.Profiles))
	for n := range c.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ClaudeDirs lists every distinct CLAUDE_CONFIG_DIR in use (for hook install).
func (c *Config) ClaudeDirs() []string {
	seen := map[string]bool{DefaultClaudeDir(): true}
	dirs := []string{DefaultClaudeDir()}
	for _, name := range c.ProfileNames() {
		d := c.Profiles[name].ConfigDir()
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// RemoteNames lists the configured remotes in display order.
func (c *Config) RemoteNames() []string {
	names := make([]string, 0, len(c.Remotes))
	for n := range c.Remotes {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// RemoteToken is the token r's API expects: its own, or the local web-token
// (the same file copied to both machines).
func (c *Config) RemoteToken(r Remote) (string, error) {
	if r.Token != "" {
		return r.Token, nil
	}
	b, err := os.ReadFile(filepath.Join(c.Home, "web-token"))
	if t := strings.TrimSpace(string(b)); err == nil && t != "" {
		return t, nil
	}
	return "", fmt.Errorf("remote %s: no token (set token, or copy its web-token to %s)", r.Name, filepath.Join(c.Home, "web-token"))
}
