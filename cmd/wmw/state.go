package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// One line in events.jsonl. The hook writes these, everything else reads them.
type Event struct {
	TS    int64  `json:"ts"`
	Ev    string `json:"ev"`
	SID   string `json:"sid"`
	Agent string `json:"agent,omitempty"` // "claude" (default when empty) or "agy"
	PID   int    `json:"pid,omitempty"`   // agent process for agents without a session registry
	CWD   string `json:"cwd,omitempty"`
	Pane  string `json:"pane,omitempty"`  // tmux
	ITerm string `json:"iterm,omitempty"` // iTerm2 session uuid
	// Ghostty's AppleScript ids don't match GHOSTTY_SURFACE_ID, so the tty is
	// what ties a session to its terminal there.
	Ghostty string `json:"ghostty,omitempty"`
	Term    string `json:"term,omitempty"` // "vscode" when in its integrated terminal
	Path    string `json:"tp,omitempty"`   // transcript path
	Text    string `json:"text,omitempty"`
}

type Session struct {
	SID, Agent, CWD, Pane, ITerm, Ghostty, Term string
	PID                                         int    // agent process from Claude's registry or hook parent, 0 when unknown
	Path                                        string // transcript, where the agent keeps titles/prompts
	Title                                       string
	State                                       string // working, idle, blocked, failed
	Prompt                                      string // last thing the user asked
	Note                                        string // what it is blocked or failed on
	Unread                                      bool   // finished or failed and not opened from the TUI since
	Updated                                     int64
}

func (s Session) Project() string { return filepath.Base(s.CWD) }

func (s Session) agentName() string {
	if s.Agent == "" {
		return "claude"
	}
	return s.Agent
}

// Sessions killed without a SessionEnd fall off after this long.
const stale = 6 * time.Hour

func statePath(name string) string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "wmw", name)
}

func eventsPath() string { return statePath("events.jsonl") }

func titlesPath() string { return statePath("titles.json") }

func loadCustomTitles() map[string]string {
	b, err := os.ReadFile(titlesPath())
	if err != nil {
		return nil
	}
	var m map[string]string
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

// setCustomTitle saves a wmw-local title override for sid, or removes it when
// name is blank so the session falls back to its automatic title.
func setCustomTitle(sid, name string) error {
	if sid == "" {
		return fmt.Errorf("empty session id")
	}
	m := loadCustomTitles()
	if m == nil {
		m = map[string]string{}
	}
	clean := strings.Join(strings.Fields(name), " ")
	if clean == "" {
		delete(m, sid)
	} else {
		m[sid] = clean
	}
	p := titlesPath()
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "titles-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, p); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

func resolveTitle(s Session, regName string, custom map[string]string) string {
	if t := strings.Join(strings.Fields(custom[s.SID]), " "); t != "" {
		return t
	}
	if t := title(s); t != "" {
		return t
	}
	if regName != "" {
		return oneLine(regName, 60)
	}
	if s.Prompt != "" {
		return oneLine(s.Prompt, 60)
	}
	return ""
}

// The TUI leaves its pid here while running; notifications only fire while
// something is around to look at. A stale file from a crash fails the liveness
// check, so it needs no cleanup.
func tuiPidPath() string { return statePath("tui.pid") }

func tuiOpen() bool {
	b, err := os.ReadFile(tuiPidPath())
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	return err == nil && p.Signal(syscall.Signal(0)) == nil
}

func readEvents() ([]Event, error) {
	f, err := os.Open(eventsPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var evs []Event
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e Event
		// a torn line from a truncation race is skipped, not fatal
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.SID != "" {
			evs = append(evs, e)
		}
	}
	return evs, sc.Err()
}

var statePrio = map[string]int{"blocked": 0, "failed": 1, "working": 2, "idle": 3}

// foldAll replays the event log into every session not explicitly closed by SessionEnd.
func foldAll(evs []Event) map[string]*Session {
	byID := map[string]*Session{}
	for _, e := range evs {
		if e.Ev == "SessionEnd" {
			delete(byID, e.SID)
			continue
		}
		s := byID[e.SID]
		if s == nil {
			if e.Ev == "Seen" {
				// Clicking a scanned session without prior hook events logs Seen;
				// do not let that materialize a blank ghost session.
				continue
			}
			s = &Session{SID: e.SID, State: "idle"}
			byID[e.SID] = s
		}
		if e.Agent != "" {
			s.Agent = e.Agent
		}
		if e.PID != 0 {
			s.PID = e.PID
		}
		if e.CWD != "" {
			s.CWD = e.CWD
		}
		if e.Pane != "" {
			s.Pane = e.Pane
		}
		if e.ITerm != "" {
			s.ITerm = e.ITerm
		}
		if e.Ghostty != "" {
			s.Ghostty = e.Ghostty
		}
		if e.Term != "" {
			s.Term = e.Term
		}
		if e.Path != "" {
			s.Path = e.Path
		}
		if e.Ev != "Seen" { // looking at a session isn't activity in it
			s.Updated = e.TS
		}
		switch e.Ev {
		case "SessionStart":
			s.State, s.Note, s.Unread = "idle", "", false
		case "Stop":
			s.State, s.Note, s.Unread = "idle", "", true
		case "Seen": // written by the TUI when you open the session
			s.Unread = false
		case "UserPromptSubmit":
			s.State, s.Prompt, s.Note, s.Unread = "working", e.Text, "", false
		case "PreToolUse", "Notification":
			s.State, s.Note = "blocked", e.Text
		case "PostToolUse":
			// the only signal that a permission prompt got answered
			if s.State == "blocked" {
				s.State, s.Note = "working", ""
			}
		case "StopFailure":
			s.State, s.Note, s.Unread = "failed", e.Text, true
		}
	}
	return byID
}

func sortSessions(out []Session) {
	sort.Slice(out, func(i, j int) bool {
		if statePrio[out[i].State] != statePrio[out[j].State] {
			return statePrio[out[i].State] < statePrio[out[j].State]
		}
		if out[i].Updated != out[j].Updated {
			return out[i].Updated > out[j].Updated
		}
		return out[i].SID < out[j].SID // ties would otherwise reshuffle every tick
	})
}

// fold replays the log into the current state of every live session,
// most urgent first.
func fold(evs []Event, now int64) []Session {
	byID := foldAll(evs)
	var out []Session
	for _, s := range byID {
		if now-s.Updated < int64(stale/time.Second) {
			out = append(out, *s)
		}
	}
	sortSessions(out)
	return out
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	return err == nil && p.Signal(syscall.Signal(0)) == nil
}

// Injectable hooks for testing process-based discovery without host interference.
var (
	scanAgyFn = scanAgySessionsCached
	ttyOfFn   = ttyOfCached
)

func liveSessions() ([]Session, error) {
	evs, err := readEvents()
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	staleSec := int64(stale / time.Second)
	home, _ := os.UserHomeDir()
	inGhostty := os.Getenv("TERM_PROGRAM") == "ghostty"

	byID := foldAll(evs)
	reg := registry()
	agyDisc := scanAgyFn()
	customTitles := loadCustomTitles()

	agyBySID := make(map[string]discoveredAgy, len(agyDisc))
	agyLocksByPID := map[int]map[string]bool{}
	for _, d := range agyDisc {
		if d.SID != "" {
			agyBySID[d.SID] = d
			if agyLocksByPID[d.PID] == nil {
				agyLocksByPID[d.PID] = map[string]bool{}
			}
			agyLocksByPID[d.PID][d.SID] = true
		}
	}

	var out []Session
	seenSID := make(map[string]bool, len(byID))
	seenPID := map[int]bool{}

	for _, sp := range byID {
		s := *sp
		isStale := now-s.Updated >= staleSec

		if s.agentName() == "agy" {
			d, hasDisc := agyBySID[s.SID]
			if hasDisc {
				if s.PID == 0 && d.PID != 0 {
					s.PID = d.PID
				}
				if s.CWD == "" && d.CWD != "" {
					s.CWD = d.CWD
				}
				if s.Path == "" && d.Path != "" {
					s.Path = d.Path
				}
				if s.Ghostty == "" && s.Pane == "" && s.ITerm == "" && s.Term == "" && inGhostty && d.TTY != "" {
					s.Ghostty = d.TTY
				}
				if s.Updated == 0 && d.Updated != 0 {
					s.Updated = d.Updated
				}
			}
			if s.PID != 0 && !pidAlive(s.PID) {
				continue // agy exited without a SessionEnd hook
			}
			if locks := agyLocksByPID[s.PID]; len(locks) > 0 && !locks[s.SID] {
				continue // process moved on to another conversation (e.g. /new)
			}
			confirmedLive := hasDisc || (s.PID != 0 && pidAlive(s.PID))
			if isStale && !confirmedLive {
				continue
			}
			if isAgySubagent(s) {
				continue // subagent whose SessionStart ran before its transcript was written
			}
		} else {
			r, known := reg[s.SID]
			if known && !r.alive {
				continue // terminal was killed, no SessionEnd ever came
			}
			if known {
				s.PID = r.PID
				if s.CWD == "" && r.CWD != "" {
					s.CWD = r.CWD
				}
				if s.Path == "" && r.CWD != "" {
					s.Path = claudeTranscriptPath(home, r.CWD, s.SID)
				}
				if s.Ghostty == "" && s.Pane == "" && s.ITerm == "" && s.Term == "" && inGhostty {
					s.Ghostty = ttyOfFn(r.PID)
				}
				// Esc fires no hook, so an interrupted turn would sit on "working" forever.
				// Claude's own status flips to idle at that moment, so trust it when it is newer.
				if s.State == "working" && r.Status == "idle" && r.StatusAt/1000 >= s.Updated {
					s.State = "idle"
				} else if s.State == "idle" && r.Status == "busy" && r.StatusAt/1000 > s.Updated {
					s.State = "working"
				}
			} else if s.PID != 0 && !pidAlive(s.PID) {
				continue // exited without a registry entry or SessionEnd hook
			}
			confirmedLive := (known && r.alive) || (s.PID != 0 && pidAlive(s.PID))
			if isStale && !confirmedLive {
				continue
			}
			regName := ""
			if known {
				regName = r.Name
			}
			s.Title = resolveTitle(s, regName, customTitles)
			out = append(out, s)
			seenSID[s.SID] = true
			if s.PID != 0 {
				seenPID[s.PID] = true
			}
			continue
		}

		s.Title = resolveTitle(s, "", customTitles)
		out = append(out, s)
		seenSID[s.SID] = true
		if s.PID != 0 {
			seenPID[s.PID] = true
		}
	}

	// Discover running Claude Code sessions that have no hook events yet (or were
	// started before hooks were installed / after log rotation).
	for _, r := range reg {
		if !r.alive || seenSID[r.SID] {
			continue
		}
		st := "idle"
		if r.Status == "busy" {
			st = "working"
		}
		tp := claudeTranscriptPath(home, r.CWD, r.SID)
		upd := r.updatedSec()
		if upd == 0 && tp != "" {
			if info, err := os.Stat(tp); err == nil {
				upd = info.ModTime().Unix()
			}
		}
		ghostty := ""
		if inGhostty {
			ghostty = ttyOfFn(r.PID)
		}
		s := Session{
			SID:     r.SID,
			Agent:   "claude",
			PID:     r.PID,
			CWD:     r.CWD,
			Ghostty: ghostty,
			Path:    tp,
			State:   st,
			Updated: upd,
		}
		s.Title = resolveTitle(s, r.Name, customTitles)
		out = append(out, s)
		seenSID[s.SID] = true
		if s.PID != 0 {
			seenPID[s.PID] = true
		}
	}

	// Discover running agy sessions that have no hook events yet.
	for _, d := range agyDisc {
		if d.SID != "" {
			if seenSID[d.SID] {
				continue
			}
			if d.Path != "" && isAgySubagent(Session{SID: d.SID, Path: d.Path}) {
				continue
			}
		} else {
			if seenPID[d.PID] {
				continue
			}
		}
		sid := d.SID
		if sid == "" {
			sid = fmt.Sprintf("agy-pid-%d", d.PID)
		}
		ghostty := ""
		if inGhostty && d.TTY != "" {
			ghostty = d.TTY
		}
		s := Session{
			SID:     sid,
			Agent:   "agy",
			PID:     d.PID,
			CWD:     d.CWD,
			Ghostty: ghostty,
			Path:    d.Path,
			State:   "idle",
			Updated: d.Updated,
		}
		s.Title = resolveTitle(s, "", customTitles)
		out = append(out, s)
		seenSID[s.SID] = true
		if s.PID != 0 {
			seenPID[s.PID] = true
		}
	}

	sortSessions(out)
	return out, nil
}

// Claude Code keeps one file per running session under ~/.claude/sessions.
// ponytail: undocumented, so anything odd about a file just means we ignore it
// and fall back to the hooks.
type registryEntry struct {
	SID       string `json:"sessionId"`
	PID       int    `json:"pid"`
	CWD       string `json:"cwd"`
	Name      string `json:"name"`
	Status    string `json:"status"`          // busy, idle
	StatusAt  int64  `json:"statusUpdatedAt"` // ms
	UpdatedAt int64  `json:"updatedAt"`       // ms
	StartedAt int64  `json:"startedAt"`       // ms
	alive     bool
}

func (r registryEntry) updatedSec() int64 {
	ms := r.StatusAt
	if r.UpdatedAt > ms {
		ms = r.UpdatedAt
	}
	if r.StartedAt > ms {
		ms = r.StartedAt
	}
	if ms <= 0 {
		return 0
	}
	return ms / 1000
}

func claudeTranscriptPath(home, cwd, sid string) string {
	if home == "" || cwd == "" || sid == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(cwd))
	for _, r := range cwd {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	p := filepath.Join(home, ".claude", "projects", b.String(), sid+".jsonl")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

func registry() map[string]registryEntry {
	home, _ := os.UserHomeDir()
	files, _ := filepath.Glob(filepath.Join(home, ".claude", "sessions", "*.json"))
	out := map[string]registryEntry{}
	for _, f := range files {
		var r registryEntry
		if b, err := os.ReadFile(f); err != nil || json.Unmarshal(b, &r) != nil || r.SID == "" {
			continue
		}
		p, err := os.FindProcess(r.PID)
		r.alive = err == nil && p.Signal(syscall.Signal(0)) == nil
		// a resumed session leaves a file per pid; the live one, then the newest, wins
		if prev, ok := out[r.SID]; !ok || (r.alive && !prev.alive) || (r.alive == prev.alive && r.StatusAt > prev.StatusAt) {
			out[r.SID] = r
		}
	}
	return out
}

type discoveredAgy struct {
	PID     int
	SID     string // conversationId from presence/<id>.lock, empty if none yet
	CWD     string
	TTY     string
	Path    string // transcript.jsonl (fallback transcript_full.jsonl) if present
	Updated int64  // transcript mtime in unix seconds, 0 when unknown
}

var (
	agyScanMu    sync.Mutex
	agyScanCache struct {
		home string
		at   time.Time
		data []discoveredAgy
	}

	ttyCacheMu sync.Mutex
	ttyCache   = map[int]struct {
		tty string
		at  time.Time
	}{}
)

func ttyOfCached(pid int) string {
	if pid <= 0 {
		return ""
	}
	ttyCacheMu.Lock()
	if c, ok := ttyCache[pid]; ok && time.Since(c.at) < 5*time.Second {
		ttyCacheMu.Unlock()
		return c.tty
	}
	ttyCacheMu.Unlock()

	t := ttyOf(pid)
	ttyCacheMu.Lock()
	ttyCache[pid] = struct {
		tty string
		at  time.Time
	}{t, time.Now()}
	ttyCacheMu.Unlock()
	return t
}

func scanAgySessionsCached() []discoveredAgy {
	home, _ := os.UserHomeDir()
	agyScanMu.Lock()
	if agyScanCache.home == home && time.Since(agyScanCache.at) < 3*time.Second {
		data := agyScanCache.data
		agyScanMu.Unlock()
		return data
	}
	agyScanMu.Unlock()

	data := scanAgySessions(home)
	agyScanMu.Lock()
	agyScanCache.home = home
	agyScanCache.at = time.Now()
	agyScanCache.data = data
	agyScanMu.Unlock()
	return data
}

func scanAgySessions(home string) []discoveredAgy {
	if home == "" {
		return nil
	}
	psOut, err := exec.Command("ps", "-axo", "pid=,tty=,comm=").Output()
	if err != nil || len(psOut) == 0 {
		return nil
	}
	ttys := parseAgyPS(psOut)
	if len(ttys) == 0 {
		return nil
	}
	pids := make([]int, 0, len(ttys))
	for pid := range ttys {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	pidStrs := make([]string, len(pids))
	for i, pid := range pids {
		pidStrs[i] = strconv.Itoa(pid)
	}
	// lsof may exit non-zero if a PID disappears mid-scan or has unreadable FDs
	// while still outputting valid records for the remaining processes.
	lsofOut, _ := exec.Command("lsof", "-n", "-P", "-a", "-p", strings.Join(pidStrs, ","), "-Fn").Output()
	if len(lsofOut) == 0 {
		return nil
	}
	geminiPrefix := filepath.Join(home, ".gemini") + string(filepath.Separator)
	return parseAgyLsof(lsofOut, ttys, geminiPrefix)
}

func parseAgyPS(out []byte) map[int]string {
	res := map[int]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		i := strings.IndexAny(line, " \t")
		if i < 0 {
			continue
		}
		pid, err := strconv.Atoi(line[:i])
		if err != nil || pid <= 0 {
			continue
		}
		rest := strings.TrimSpace(line[i:])
		j := strings.IndexAny(rest, " \t")
		if j < 0 {
			continue
		}
		ttyStr := rest[:j]
		comm := strings.TrimSpace(rest[j:])
		if filepath.Base(strings.TrimPrefix(comm, "-")) != "agy" {
			continue
		}
		tty := ""
		if strings.Trim(ttyStr, "?") != "" {
			tty = "/dev/" + ttyStr
		}
		res[pid] = tty
	}
	return res
}

func parseAgyLsof(out []byte, ttys map[int]string, geminiPrefix string) []discoveredAgy {
	type lockRef struct {
		appDir string
		sid    string
	}
	type procInfo struct {
		cwd       string
		homeMatch bool
		locks     []lockRef
		seenLock  map[string]bool
	}
	byPID := map[int]*procInfo{}
	var pidOrder []int
	curPID := 0
	curFD := ""

	const presenceMarker = string(filepath.Separator) + "presence" + string(filepath.Separator)

	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if len(line) < 2 {
			continue
		}
		tag, val := line[0], line[1:]
		switch tag {
		case 'p':
			pid, err := strconv.Atoi(val)
			if err != nil || pid <= 0 {
				curPID = 0
				continue
			}
			curPID = pid
			curFD = ""
			if byPID[pid] == nil {
				byPID[pid] = &procInfo{seenLock: map[string]bool{}}
				pidOrder = append(pidOrder, pid)
			}
		case 'f':
			curFD = val
		case 'n':
			info := byPID[curPID]
			if info == nil {
				continue
			}
			if curFD == "cwd" && info.cwd == "" {
				info.cwd = val
			}
			if geminiPrefix != "" && strings.HasPrefix(val, geminiPrefix) {
				info.homeMatch = true
				if strings.HasSuffix(val, ".lock") {
					if idx := strings.LastIndex(val, presenceMarker); idx >= 0 {
						appDir := val[:idx]
						sid := strings.TrimSuffix(val[idx+len(presenceMarker):], ".lock")
						if sid != "" && !strings.ContainsRune(sid, filepath.Separator) && !info.seenLock[sid] {
							info.seenLock[sid] = true
							info.locks = append(info.locks, lockRef{appDir: appDir, sid: sid})
						}
					}
				}
			}
		}
	}

	sort.Ints(pidOrder)
	var disc []discoveredAgy
	for _, pid := range pidOrder {
		info := byPID[pid]
		if !info.homeMatch {
			continue
		}
		if len(info.locks) > 0 {
			for _, lk := range info.locks {
				tp, upd := agyTranscriptFor(lk.appDir, lk.sid)
				disc = append(disc, discoveredAgy{
					PID:     pid,
					SID:     lk.sid,
					CWD:     info.cwd,
					TTY:     ttys[pid],
					Path:    tp,
					Updated: upd,
				})
			}
		} else if info.cwd != "" {
			disc = append(disc, discoveredAgy{
				PID: pid,
				CWD: info.cwd,
				TTY: ttys[pid],
			})
		}
	}
	return disc
}

func agyTranscriptFor(appDir, sid string) (path string, updated int64) {
	logsDir := filepath.Join(appDir, "brain", sid, ".system_generated", "logs")
	for _, name := range []string{"transcript.jsonl", "transcript_full.jsonl"} {
		p := filepath.Join(logsDir, name)
		if st, err := os.Stat(p); err == nil {
			return p, st.ModTime().Unix()
		}
	}
	return "", 0
}

// Claude rewrites an ai-title record in the transcript every turn, and /rename
// appends a custom-title. Reading the file is cheap but not free, so cache briefly.
var (
	titleMu    sync.Mutex
	titleCache = map[string]struct {
		t  string
		at time.Time
	}{}

	subagentMu    sync.Mutex
	subagentCache = map[string]struct {
		sub bool
		at  time.Time
	}{}
)

func isAgySubagent(s Session) bool {
	if s.Path == "" {
		return false
	}
	key := s.SID + "\x00" + s.Path
	subagentMu.Lock()
	if c, ok := subagentCache[key]; ok && time.Since(c.at) < 5*time.Second {
		subagentMu.Unlock()
		return c.sub
	}
	subagentMu.Unlock()

	sub, known := agySubagentTranscript(s.Path)
	if known {
		subagentMu.Lock()
		subagentCache[key] = struct {
			sub bool
			at  time.Time
		}{sub, time.Now()}
		subagentMu.Unlock()
	}
	return sub
}

// agySubagentTranscript reports whether an agy transcript belongs to a subagent
// rather than a user-initiated session. Subagents receive their assignment as a
// SYSTEM_MESSAGE ([Message] ... sender=<parent>) and never have a USER_INPUT
// before the model starts responding. known is false when the file does not
// exist yet or has no decisive step yet.
func agySubagentTranscript(path string) (subagent, known bool) {
	if path == "" {
		return false, false
	}
	f, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for range 32 {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var rec struct {
				Type    string `json:"type"`
				Content string `json:"content"`
			}
			if json.Unmarshal(line, &rec) == nil {
				switch rec.Type {
				case "USER_INPUT":
					return false, true
				case "SYSTEM_MESSAGE":
					if strings.Contains(rec.Content, "[Message]") && strings.Contains(rec.Content, "sender=") {
						return true, true
					}
				case "PLANNER_RESPONSE":
					return true, true
				}
			}
		}
		if err != nil {
			break
		}
	}
	return false, false
}

func title(s Session) string {
	if s.Path == "" {
		return ""
	}
	titleMu.Lock()
	defer titleMu.Unlock()
	if c, ok := titleCache[s.SID]; ok && time.Since(c.at) < 5*time.Second {
		return c.t
	}
	t := lastTitle(s.Path)
	titleCache[s.SID] = struct {
		t  string
		at time.Time
	}{t, time.Now()}
	return t
}

// lastTitle prefers a name the user set with /rename over Claude's own summary.
// ponytail: reads the whole transcript, at most once per 5s per session. Tail-read
// the ai-title and pin the custom-title if this ever shows up in a profile.
func lastTitle(path string) string {
	buf, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, k := range [...]struct{ typ, field string }{{"custom-title", "customTitle"}, {"ai-title", "aiTitle"}} {
		i := bytes.LastIndex(buf, []byte(`"type":"`+k.typ+`"`))
		if i < 0 {
			continue
		}
		start := bytes.LastIndexByte(buf[:i], '\n') + 1
		end := bytes.IndexByte(buf[i:], '\n')
		if end < 0 {
			end = len(buf)
		} else {
			end += i
		}
		var rec map[string]string
		if json.Unmarshal(buf[start:end], &rec) == nil && rec[k.field] != "" {
			return rec[k.field]
		}
	}
	return firstPrompt(buf)
}

// firstPrompt is the fallback for a young session with no title yet, which is
// what Claude's own session picker shows too. Also parses agy's transcript.jsonl.
func firstPrompt(buf []byte) string {
	for _, line := range bytes.Split(buf, []byte{'\n'}) {
		if bytes.Contains(line, []byte(`"type":"user"`)) {
			var rec struct {
				Sidechain bool `json:"isSidechain"`
				Message   struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			var text string
			// content is a string for typed prompts and an array for tool results;
			// slash commands arrive wrapped in <command-...> tags
			if json.Unmarshal(line, &rec) == nil && !rec.Sidechain &&
				json.Unmarshal(rec.Message.Content, &text) == nil && text != "" && text[0] != '<' {
				return oneLine(text, 60)
			}
			continue
		}
		if bytes.Contains(line, []byte(`"type":"USER_INPUT"`)) {
			var rec struct {
				Source  string `json:"source"`
				Content string `json:"content"`
			}
			if json.Unmarshal(line, &rec) == nil && (rec.Source == "" || rec.Source == "USER_EXPLICIT") {
				if text := extractUserRequest(rec.Content); text != "" {
					return oneLine(text, 60)
				}
			}
		}
	}
	return ""
}

// extractUserRequest unwraps agy's <USER_REQUEST>...</USER_REQUEST> envelope
// when present, returning plain user text.
func extractUserRequest(s string) string {
	const openTag, closeTag = "<USER_REQUEST>", "</USER_REQUEST>"
	if _, rest, ok := strings.Cut(s, openTag); ok {
		if body, _, ok := strings.Cut(rest, closeTag); ok {
			return strings.TrimSpace(body)
		}
		return strings.TrimSpace(rest)
	}
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "<") {
		return ""
	}
	return s
}

// lastAssistantMessage returns the last non-empty model reply from an agy
// transcript.jsonl, used as the body of an idle notification.
func lastAssistantMessage(path string) string {
	if path == "" {
		return ""
	}
	buf, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := bytes.Split(buf, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if !bytes.Contains(line, []byte(`"type":"PLANNER_RESPONSE"`)) {
			continue
		}
		var rec struct {
			Content string `json:"content"`
		}
		if json.Unmarshal(line, &rec) == nil && strings.TrimSpace(rec.Content) != "" {
			return oneLine(rec.Content, 120)
		}
	}
	return ""
}
