package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func TestFold(t *testing.T) {
	ev := func(ts int64, name, sid, text string) Event {
		return Event{TS: ts, Ev: name, SID: sid, CWD: "/repos/" + sid, Text: text}
	}
	const now = 100_000
	evs := []Event{
		// a: full round trip through a permission prompt, ends idle
		ev(now-50, "SessionStart", "a", ""),
		ev(now-40, "UserPromptSubmit", "a", "fix  the\ntests"),
		ev(now-30, "Notification", "a", "permission for Bash"),
		ev(now-20, "PostToolUse", "a", ""),
		ev(now-10, "Stop", "a", ""),
		// b: stuck on a question, never saw SessionStart
		ev(now-9, "UserPromptSubmit", "b", "refactor"),
		ev(now-8, "PreToolUse", "b", "AskUserQuestion"),
		// c: closed
		ev(now-7, "UserPromptSubmit", "c", "x"),
		ev(now-6, "SessionEnd", "c", ""),
		// d: killed terminal, long ago
		ev(1, "UserPromptSubmit", "d", "x"),
	}

	got := fold(evs, now)
	want := []struct{ sid, state, prompt, note string }{
		{"b", "blocked", "refactor", "AskUserQuestion"},
		{"a", "idle", "fix  the\ntests", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d sessions, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.SID != w.sid || g.State != w.state || g.Prompt != w.prompt || g.Note != w.note {
			t.Errorf("row %d: got %+v, want %+v", i, g, w)
		}
	}

	// mid-flight: blocked flips back to working on the next tool result
	mid := fold(evs[:4], now)
	if mid[0].State != "working" || mid[0].Note != "" {
		t.Errorf("after PostToolUse: %+v", mid[0])
	}
	// unread: set by Stop, cleared by opening it or typing into it
	if !got[1].Unread {
		t.Error("a should be unread after Stop")
	}
	seen := fold(append(evs, Event{TS: now, Ev: "Seen", SID: "a"}), now)
	if seen[1].Unread || seen[1].Updated != now-10 {
		t.Errorf("Seen should clear unread without touching Updated: %+v", seen[1])
	}
	for _, s := range fold(append(evs, Event{TS: now, Ev: "UserPromptSubmit", SID: "a", Text: "more"}), now) {
		if s.SID == "a" && s.Unread {
			t.Errorf("typing should clear unread: %+v", s)
		}
	}
	if oneLine("fix  the\ntests", 60) != "fix the tests" {
		t.Errorf("oneLine: %q", oneLine("fix  the\ntests", 60))
	}
}

func TestRows(t *testing.T) {
	m := model{open: map[string]bool{}, sessions: []Session{
		{SID: "l3", CWD: "/r/luna", State: "blocked"},
		{SID: "a1", CWD: "/r/aw", State: "working"},
		{SID: "l1", CWD: "/r/luna", State: "working"},
		{SID: "l2", CWD: "/r/luna", State: "idle"},
	}}
	rs := m.rows()
	if len(rs) != 2 || rs[0].n != 3 || rs[0].s.SID != "l3" || rs[1].key != "a1" {
		t.Fatalf("collapsed: %+v", rs)
	}
	m.open["luna"] = true
	rs = m.rows()
	if len(rs) != 5 || !rs[1].child || rs[3].s.SID != "l2" || rs[4].key != "a1" {
		t.Fatalf("expanded: %+v", rs)
	}
}

func TestLastTitle(t *testing.T) {
	p := t.TempDir() + "/t.jsonl"
	os.WriteFile(p, []byte(`{"type":"ai-title","aiTitle":"old","sessionId":"x"}
{"type":"assistant","message":"lots of stuff"}
{"type":"ai-title","aiTitle":"Terminal-based Orca Ade alternative","sessionId":"x"}
{"type":"last-prompt","lastPrompt":"hi"}
`), 0o600)
	if got := lastTitle(p); got != "Terminal-based Orca Ade alternative" {
		t.Errorf("lastTitle = %q", got)
	}
	if lastTitle(p+".missing") != "" {
		t.Error("missing file should give empty title")
	}
	// a /rename earlier in the file beats a newer ai-title
	os.WriteFile(p, []byte(`{"type":"custom-title","customTitle":"cascade-parent-bg-settings","sessionId":"x"}
{"type":"ai-title","aiTitle":"Some generated summary","sessionId":"x"}
`), 0o600)
	if got := lastTitle(p); got != "cascade-parent-bg-settings" {
		t.Errorf("custom title should win, got %q", got)
	}
	// no title records yet: first real prompt, skipping slash commands and tool results
	os.WriteFile(p, []byte(`{"type":"user","message":{"role":"user","content":"<command-name>/clear</command-name>"}}
{"type":"user","isSidechain":true,"message":{"role":"user","content":"subagent prompt"}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"x"}]}}
{"type":"user","message":{"role":"user","content":"okay"}}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Sure."}]}}
`), 0o600)
	if got := lastTitle(p); got != "okay" {
		t.Errorf("first prompt fallback, got %q", got)
	}
}

func TestTuiOpen(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if tuiOpen() {
		t.Error("no pid file should read as closed")
	}
	os.MkdirAll(filepath.Dir(tuiPidPath()), 0o700)
	os.WriteFile(tuiPidPath(), []byte(strconv.Itoa(os.Getpid())), 0o600)
	if !tuiOpen() {
		t.Error("own pid should read as open")
	}
	os.WriteFile(tuiPidPath(), []byte("999999"), 0o600) // nothing runs there
	if tuiOpen() {
		t.Error("dead pid should read as closed")
	}
}

func TestConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if loadConfig().Idle != "both" {
		t.Error("default should be both")
	}
	if err := runConfig([]string{"idle", "loud"}); err == nil {
		t.Error("bad style should be rejected")
	}
	if err := runConfig([]string{"idle", "sound"}); err != nil {
		t.Fatal(err)
	}
	if loadConfig().Idle != "sound" {
		t.Error("setting did not persist")
	}
	if err := runConfig([]string{"sound", "NoSuchSound"}); err == nil {
		t.Error("unknown sound should be rejected")
	}
	if err := runConfig([]string{"sound", "Hero"}); err != nil {
		t.Skip("no system sounds here:", err) // linux CI
	}
	if loadConfig().Sound != "Hero" {
		t.Error("sound did not persist")
	}
	custom := t.TempDir() + "/ding.aiff"
	os.WriteFile(custom, []byte("x"), 0o600)
	if err := runConfig([]string{"sound", custom}); err != nil || loadConfig().Sound != custom {
		t.Errorf("custom path: err=%v cfg=%+v", err, loadConfig())
	}
	// a config written by the short-lived two-sound version keeps its idle sound
	os.WriteFile(configPath(), []byte(`{"idle":"both","idleSound":"Pop","alertSound":"Sosumi"}`), 0o600)
	if loadConfig().Sound != "Pop" {
		t.Errorf("legacy idleSound not picked up: %+v", loadConfig())
	}
}

func TestRegistryCorrections(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	os.MkdirAll(home+"/.claude/sessions", 0o700)
	os.MkdirAll(home+"/wmw", 0o700)
	now := time.Now().Unix()
	write := func(name string, e Event) {
		b, _ := json.Marshal(e)
		f, _ := os.OpenFile(eventsPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		f.Write(append(b, '\n'))
		f.Close()
	}
	write("", Event{TS: now - 60, Ev: "UserPromptSubmit", SID: "esc", CWD: "/r/esc", Text: "x"})
	write("", Event{TS: now - 60, Ev: "UserPromptSubmit", SID: "busy", CWD: "/r/busy", Text: "y"})
	write("", Event{TS: now - 60, Ev: "UserPromptSubmit", SID: "killed", CWD: "/r/killed", Text: "z"})
	write("", Event{TS: now - 60, Ev: "UserPromptSubmit", SID: "unknown", CWD: "/r/unknown", Text: "w"})
	me := os.Getpid()
	reg := func(file, sid string, pid int, status string, at int64) {
		b, _ := json.Marshal(map[string]any{"sessionId": sid, "pid": pid, "status": status, "statusUpdatedAt": at * 1000})
		os.WriteFile(home+"/.claude/sessions/"+file, b, 0o600)
	}
	reg("1.json", "esc", me, "idle", now-30)     // interrupted after the prompt: should read idle
	reg("2.json", "busy", me, "busy", now-30)    // still going
	reg("3.json", "killed", 999999, "idle", now) // dead pid: should vanish
	// "unknown" has no registry file: left alone

	ss, err := liveSessions()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range ss {
		got[s.SID] = s.State
	}
	want := map[string]string{"esc": "idle", "busy": "working", "unknown": "working"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for sid, st := range want {
		if got[sid] != st {
			t.Errorf("%s: got %s, want %s", sid, got[sid], st)
		}
	}
}

func TestAgyTranscriptAndTitle(t *testing.T) {
	p := t.TempDir() + "/transcript.jsonl"
	os.WriteFile(p, []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nadd agy support\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nnow\n</ADDITIONAL_METADATA>"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Working on it."}
{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":""}
{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Done!\nAll tests pass."}
`), 0o600)
	if got := lastTitle(p); got != "add agy support" {
		t.Errorf("lastTitle(agy) = %q, want %q", got, "add agy support")
	}
	if got := lastAssistantMessage(p); got != "Done! All tests pass." {
		t.Errorf("lastAssistantMessage = %q, want %q", got, "Done! All tests pass.")
	}
}

func TestAgyHookLifecycle(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", "conv-1")
	t.Setenv("TERM_PROGRAM", "")

	call := func(args []string, payload string) string {
		var out bytes.Buffer
		handleHook(args, strings.NewReader(payload), &out)
		return out.String()
	}

	// Claude hook must emit nothing on stdout.
	if out := call(nil, `{"hook_event_name":"SessionStart","session_id":"c1","cwd":"/r/c"}`); out != "" {
		t.Fatalf("claude hook wrote stdout: %q", out)
	}

	// Subagent event (conversationId != root) is ignored, still emits {}.
	if out := call([]string{"agy"}, `{"hookEventName":"SessionStart","conversationId":"sub-1","cwd":"/r/a"}`); out != "{}\n" {
		t.Fatalf("agy subagent stdout = %q, want {}\n", out)
	}

	// Full agy turn: SessionStart -> PreInvocation(0) -> PreInvocation(1 ignored) -> PreToolUse(ask_question) -> PostToolUse -> Stop(NO_TOOL_CALL)
	for _, payload := range []string{
		`{"hookEventName":"SessionStart","conversationId":"conv-1","workspacePaths":["/r/agy"]}`,
		`{"hookEventName":"PreInvocation","conversationId":"conv-1","cwd":"/r/agy","invocationNum":0,"lastUserInput":"implement agy hooks"}`,
		`{"hookEventName":"PreInvocation","conversationId":"conv-1","cwd":"/r/agy","invocationNum":1,"lastUserInput":"ignored follow-up"}`,
		`{"hookEventName":"PreToolUse","conversationId":"conv-1","cwd":"/r/agy","toolCall":{"id":"t1","name":"ask_question","args":{"questions":[{"question":"Which terminal?"}]}}}`,
	} {
		if out := call([]string{"agy"}, payload); out != "{}\n" {
			t.Fatalf("agy stdout = %q, want {}\n", out)
		}
	}

	evs, err := readEvents()
	if err != nil {
		t.Fatal(err)
	}
	ss := fold(evs, time.Now().Unix())
	var agySess *Session
	for i := range ss {
		if ss[i].SID == "conv-1" {
			agySess = &ss[i]
		}
	}
	if agySess == nil {
		t.Fatalf("conv-1 not found in %+v", ss)
	}
	if agySess.Agent != "agy" || agySess.State != "blocked" || agySess.Prompt != "implement agy hooks" || agySess.Note != "Which terminal?" {
		t.Fatalf("blocked state mismatch: %+v", *agySess)
	}

	// PostToolUse unblocks back to working.
	call([]string{"agy"}, `{"hookEventName":"PostToolUse","conversationId":"conv-1","cwd":"/r/agy","toolCall":{"id":"t1","name":"ask_question"}}`)
	evs, _ = readEvents()
	for _, s := range fold(evs, time.Now().Unix()) {
		if s.SID == "conv-1" && s.State != "working" {
			t.Fatalf("after PostToolUse: got %s, want working", s.State)
		}
	}

	// Stop with NO_TOOL_CALL flips to idle and unread.
	call([]string{"agy"}, `{"hookEventName":"Stop","conversationId":"conv-1","cwd":"/r/agy","terminationReason":"NO_TOOL_CALL"}`)
	evs, _ = readEvents()
	for _, s := range fold(evs, time.Now().Unix()) {
		if s.SID == "conv-1" && (s.State != "idle" || !s.Unread) {
			t.Fatalf("after Stop NO_TOOL_CALL: %+v", s)
		}
	}

	// Stop with ERROR marks failed and unread.
	call([]string{"agy"}, `{"hookEventName":"Stop","conversationId":"conv-1","cwd":"/r/agy","terminationReason":"ERROR","error":"rate limited"}`)
	evs, _ = readEvents()
	for _, s := range fold(evs, time.Now().Unix()) {
		if s.SID == "conv-1" && (s.State != "failed" || s.Note != "rate limited" || !s.Unread) {
			t.Fatalf("after Stop ERROR: %+v", s)
		}
	}

	// Stop with USER_CANCELED flips to idle and seen (not unread).
	call([]string{"agy"}, `{"hookEventName":"Stop","conversationId":"conv-1","cwd":"/r/agy","terminationReason":"USER_CANCELED"}`)
	evs, _ = readEvents()
	for _, s := range fold(evs, time.Now().Unix()) {
		if s.SID == "conv-1" && (s.State != "idle" || s.Unread) {
			t.Fatalf("after USER_CANCELED: %+v", s)
		}
	}
}

func TestAgyLiveSessionPID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	now := time.Now().Unix()

	appendEvent(Event{TS: now - 10, Ev: "UserPromptSubmit", SID: "alive", Agent: "agy", PID: os.Getpid(), CWD: "/r/alive", Text: "live task"})
	appendEvent(Event{TS: now - 10, Ev: "UserPromptSubmit", SID: "dead", Agent: "agy", PID: 999999, CWD: "/r/dead", Text: "dead task"})
	appendEvent(Event{TS: now - 10, Ev: "UserPromptSubmit", SID: "nopid", Agent: "agy", PID: 0, CWD: "/r/nopid", Text: "unknown pid"})

	ss, err := liveSessions()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range ss {
		got[s.SID] = s.Title
	}
	if len(got) != 2 || got["alive"] != "live task" || got["nopid"] != "unknown pid" {
		t.Fatalf("liveSessions(agy) = %v, want alive & nopid", got)
	}
}

func TestInstallAgy(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".gemini", "config")
	os.MkdirAll(cfgDir, 0o755)
	hooksPath := filepath.Join(cfgDir, "hooks.json")
	os.WriteFile(hooksPath, []byte(`{"other-hook":{"Stop":[{"type":"command","command":"echo hi"}]}}`), 0o600)

	if err := installAgy(home, "/usr/local/bin/wmw"); err != nil {
		t.Fatal(err)
	}
	// Run twice to verify idempotence.
	if err := installAgy(home, "/usr/local/bin/wmw"); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg["other-hook"]; !ok {
		t.Error("existing hook entry was lost")
	}
	wmwHook, ok := cfg["wmw"].(map[string]any)
	if !ok {
		t.Fatalf("missing wmw hook entry: %+v", cfg)
	}
	for _, ev := range []string{"SessionStart", "PreInvocation", "PreToolUse", "PostToolUse", "Stop"} {
		if _, ok := wmwHook[ev]; !ok {
			t.Errorf("missing %s in wmw agy hook", ev)
		}
	}
	if _, err := os.Stat(hooksPath + ".bak"); err != nil {
		t.Errorf("expected backup file: %v", err)
	}
}

func TestTUIImprovements(t *testing.T) {
	now := time.Now().Unix()
	m := model{
		width:  90,
		height: 20,
		open:   map[string]bool{},
		cfg:    config{Idle: "both", Sound: "Glass"},
		sessions: []Session{
			{SID: "l1", Agent: "agy", Ghostty: "/dev/ttys001", CWD: "/r/luna", Title: "add agy support", State: "blocked", Note: "Which terminal?", Updated: now - 15},
			{SID: "l2", Agent: "claude", CWD: "/r/luna", Title: "fix tests", State: "working", Updated: now - 120},
			{SID: "s1", Agent: "claude", CWD: "/r/solo", Title: "refactor api", State: "failed", Note: "rate limited", Updated: now - 3600},
		},
	}

	view := m.View()
	lines := strings.Split(view, "\n")
	// Full-height pinned layout must fill exactly m.height lines with no trailing newline overflow.
	if len(lines) != m.height {
		t.Fatalf("expected %d lines for full-height layout, got %d:\n%s", m.height, len(lines), view)
	}
	// Header shows app name and live state counts.
	if !strings.Contains(lines[0], "wmw") || !strings.Contains(lines[0], "1 blocked") || !strings.Contains(lines[0], "1 failed") || !strings.Contains(lines[0], "1 working") {
		t.Errorf("header missing counts: %q", lines[0])
	}
	// Collapsed group shows inline state summary without hover.
	if !strings.Contains(view, "1 blocked · 1 working") {
		t.Errorf("expected collapsed group summary in view:\n%s", view)
	}
	// Blocked/failed Note is surfaced directly in the row, along with agent and age.
	if !strings.Contains(view, "rate limited") || !strings.Contains(view, "claude") || !strings.Contains(view, "1h") {
		t.Errorf("expected note, agent, and age in view:\n%s", view)
	}

	// Right arrow expands group; moving down onto child shows full detail strip (CWD · agy · Ghostty + Note).
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	m = next.(model)
	if !m.open["luna"] {
		t.Fatal("expected 'l' to expand luna group")
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m = next.(model)
	if !m.rows()[m.cursor].child {
		t.Fatalf("expected cursor on child row, got %+v", m.rows()[m.cursor])
	}
	expandedView := m.View()
	if !strings.Contains(expandedView, "/r/luna · agy · Ghostty") || !strings.Contains(expandedView, "Which terminal?") {
		t.Errorf("expected detail strip with terminal and note:\n%s", expandedView)
	}

	// Pressing 'h' on child collapses parent group, moves cursor to header, and clears stale error msg.
	m.msg = "stale jump error"
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'h'}})
	m = next.(model)
	if m.open["luna"] || m.rows()[m.cursor].key != "grp:luna" {
		t.Fatalf("expected 'h' on child to collapse and select header, got open=%v row=%+v", m.open["luna"], m.rows()[m.cursor])
	}
	if m.msg != "" {
		t.Errorf("expected navigation key to clear stale msg, got %q", m.msg)
	}

	// Clicking a group header row at headerLines toggles it open.
	next, _ = m.Update(tea.MouseMsg{X: 4, Y: headerLines, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m = next.(model)
	if !m.open["luna"] {
		t.Fatal("expected clicking row at headerLines to expand luna group")
	}

	// Narrow terminal widths must never wrap any line in the full-height view.
	for _, w := range []int{30, 40, 55, 80, 100} {
		m.width = w
		viewLines := strings.Split(m.View(), "\n")
		if len(viewLines) != m.height {
			t.Errorf("width %d: got %d lines, want %d", w, len(viewLines), m.height)
		}
		for i, ln := range viewLines {
			if lipgloss.Width(ln) > w {
				t.Errorf("width %d line %d wrapped (%d > %d): %q", w, i, lipgloss.Width(ln), w, ln)
			}
		}
	}

	// Empty state also fills full height cleanly.
	empty := model{width: 80, height: 15, open: map[string]bool{}, cfg: config{Idle: "both", Sound: "Glass"}}
	if got := len(strings.Split(empty.View(), "\n")); got != 15 {
		t.Errorf("empty state lines = %d, want 15", got)
	}

	// Clicking idle vs sound region on settingsRow.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m.width = 80
	iStart, _, _, _ := m.settingsHitRanges()
	next, _ = m.Update(tea.MouseMsg{X: iStart + 1, Y: m.settingsRow(), Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m = next.(model)
	if m.cfg.Idle != "banner" {
		t.Errorf("clicking idle region should cycle idle to banner, got %q", m.cfg.Idle)
	}
	_, _, sStart, _ := m.settingsHitRanges()
	beforeSound := m.cfg.Sound
	next, _ = m.Update(tea.MouseMsg{X: sStart + 1, Y: m.settingsRow(), Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m = next.(model)
	if len(systemSounds()) > 1 && m.cfg.Sound == beforeSound {
		t.Errorf("clicking sound region should cycle sound from %q", beforeSound)
	}
}

func TestFormatAge(t *testing.T) {
	const now = 100_000
	cases := []struct {
		updated int64
		want    string
	}{
		{0, ""},
		{now - 12, "12s"},
		{now - 125, "2m"},
		{now - 7200, "2h"},
		{now - 90000, "1d"},
	}
	for _, tc := range cases {
		if got := formatAge(tc.updated, now); got != tc.want {
			t.Errorf("formatAge(%d) = %q, want %q", tc.updated, got, tc.want)
		}
	}
}

func TestTUIStopSessionAndGroup(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	origAlive, origComm, origStop := pidAliveFn, procCommFn, stopProcessFn
	t.Cleanup(func() {
		pidAliveFn, procCommFn, stopProcessFn = origAlive, origComm, origStop
	})

	alive := map[int]bool{101: true, 102: true, 201: true, 301: true, 401: true}
	comms := map[int]string{101: "claude", 102: "agy", 201: "agy", 301: "zsh", 401: "claude"}
	var stoppedPIDs []int

	pidAliveFn = func(pid int) bool { return alive[pid] }
	procCommFn = func(pid int) string { return comms[pid] }
	stopProcessFn = func(pid int) error {
		stoppedPIDs = append(stoppedPIDs, pid)
		alive[pid] = false
		return nil
	}

	now := time.Now().Unix()
	for _, e := range []Event{
		{TS: now, Ev: "UserPromptSubmit", SID: "s-solo", CWD: "/r/solo", PID: 401, Text: "task"},
		{TS: now, Ev: "UserPromptSubmit", SID: "g-1", CWD: "/r/luna", PID: 101, Text: "a"},
		{TS: now, Ev: "UserPromptSubmit", SID: "g-2", CWD: "/r/luna", PID: 102, Text: "b"},
		{TS: now, Ev: "UserPromptSubmit", SID: "sh-1", CWD: "/r/shared-a", Agent: "agy", PID: 201, Text: "x"},
		{TS: now, Ev: "UserPromptSubmit", SID: "sh-2", CWD: "/r/shared-b", Agent: "agy", PID: 201, Text: "y"},
	} {
		appendEvent(e)
	}

	m := model{
		width:  100,
		height: 20,
		open:   map[string]bool{},
		cfg:    config{Idle: "both", Sound: "Glass"},
		sessions: []Session{
			{SID: "g-1", CWD: "/r/luna", PID: 101, State: "blocked", Updated: now},
			{SID: "g-2", CWD: "/r/luna", PID: 102, State: "working", Updated: now},
			{SID: "s-solo", CWD: "/r/solo", PID: 401, State: "working", Updated: now},
			{SID: "sh-1", CWD: "/r/shared-a", Agent: "agy", PID: 201, State: "idle", Updated: now},
			{SID: "sh-2", CWD: "/r/shared-b", Agent: "agy", PID: 201, State: "idle", Updated: now},
			{SID: "nopid", CWD: "/r/nopid", PID: 0, State: "idle", Updated: now},
			{SID: "prot", CWD: "/r/prot", PID: 301, State: "idle", Updated: now},
			{SID: "dead", CWD: "/r/dead", PID: 999, State: "idle", Updated: now},
		},
	}

	// 1. Collapsed group header: 'x' prompts, 'n' cancels.
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m = next.(model)
	if m.confirm == nil || !strings.Contains(m.View(), "Stop 2 sessions in luna? [y/N]") {
		t.Fatalf("expected group confirmation prompt, confirm=%+v\n%s", m.confirm, m.View())
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m = next.(model)
	if m.confirm != nil {
		t.Fatal("expected 'n' to cancel confirmation")
	}

	// 2. Confirm group stop with 'y': stops both PIDs and writes SessionEnd events.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m = next.(model)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = next.(model)
	if m.confirm != nil || cmd == nil {
		t.Fatalf("expected 'y' to start stopCmd, confirm=%+v cmd=%v", m.confirm, cmd)
	}
	msg := cmd()
	sm, ok := msg.(stopMsg)
	if !ok || sm.err || sm.text != "stopped 2 sessions in luna" {
		t.Fatalf("unexpected stopMsg: %+v", msg)
	}
	if !slices.Equal(stoppedPIDs, []int{101, 102}) {
		t.Fatalf("stoppedPIDs = %v, want [101 102]", stoppedPIDs)
	}
	evs, _ := readEvents()
	for _, s := range fold(evs, now+1) {
		if s.SID == "g-1" || s.SID == "g-2" {
			t.Errorf("expected %s to have SessionEnd recorded", s.SID)
		}
	}

	// 3. Single session stop prompt shows comm & pid, and mouse click cancels it.
	m.cursor = 1 // s-solo
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m = next.(model)
	if m.confirm == nil || !strings.Contains(m.confirm.prompt(), "Stop solo (claude, pid 401)? [y/N]") {
		t.Fatalf("unexpected solo prompt: %+v", m.confirm)
	}
	next, _ = m.Update(tea.MouseMsg{X: 5, Y: headerLines, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m = next.(model)
	if m.confirm != nil {
		t.Fatal("expected mouse click to cancel confirmation")
	}

	// 4. Shared PID warns about other sessions sharing the PID.
	m.cursor = 2 // sh-1
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m = next.(model)
	if m.confirm == nil || !strings.Contains(m.confirm.prompt(), "shared with 1 other session") {
		t.Fatalf("expected shared PID warning, got %+v", m.confirm)
	}
	m.confirm = nil

	// 5. Missing PID reports an error without entering confirmation.
	m.cursor = 4 // nopid
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m = next.(model)
	if m.confirm != nil || !m.msgErr || !strings.Contains(m.msg, "no PID known") {
		t.Fatalf("expected no-PID error, confirm=%+v msg=%q err=%v", m.confirm, m.msg, m.msgErr)
	}

	// 6. Protected process (zsh) is refused.
	m.cursor = 5 // prot
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m = next.(model)
	if m.confirm != nil || !m.msgErr || !strings.Contains(m.msg, "refusing to stop zsh") {
		t.Fatalf("expected protected process refusal, confirm=%+v msg=%q err=%v", m.confirm, m.msg, m.msgErr)
	}

	// 7. Already-dead PID cleans up with SessionEnd immediately.
	appendEvent(Event{TS: now, Ev: "UserPromptSubmit", SID: "dead", CWD: "/r/dead", PID: 999, Text: "gone"})
	m.cursor = 6 // dead
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m = next.(model)
	if m.confirm != nil || m.msgErr || !strings.Contains(m.msg, "already stopped") || cmd == nil {
		t.Fatalf("expected already-stopped cleanup, confirm=%+v msg=%q err=%v", m.confirm, m.msg, m.msgErr)
	}
	evs, _ = readEvents()
	for _, s := range fold(evs, now+1) {
		if s.SID == "dead" {
			t.Error("expected dead session to be ended in events.jsonl")
		}
	}
}

func TestStopProcessRealAndEscalation(t *testing.T) {
	origGrace, origPoll := stopGrace, stopPoll
	stopGrace = 250 * time.Millisecond
	stopPoll = 25 * time.Millisecond
	t.Cleanup(func() {
		stopGrace, stopPoll = origGrace, origPoll
	})

	// Clean SIGTERM exit.
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	if err := stopProcess(cmd.Process.Pid); err != nil {
		t.Fatalf("stopProcess(sleep) failed: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sleep process did not exit after stopProcess")
	}

	// SIGTERM ignored -> escalates to SIGKILL.
	if perl, err := exec.LookPath("perl"); err == nil {
		ign := exec.Command(perl, "-e", `$SIG{TERM}="IGNORE"; $|=1; print "ready\n"; sleep 60`)
		stdout, err := ign.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := ign.Start(); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 6)
		stdout.Read(buf) // wait until SIGTERM trap is installed
		ignDone := make(chan error, 1)
		go func() { ignDone <- ign.Wait() }()

		if err := stopProcess(ign.Process.Pid); err != nil {
			t.Fatalf("stopProcess(ignore SIGTERM) failed: %v", err)
		}
		select {
		case <-ignDone:
		case <-time.After(2 * time.Second):
			t.Fatal("SIGTERM-ignoring process did not exit after SIGKILL escalation")
		}
	}
}

func TestClaudeFallbackPIDLiveness(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	now := time.Now().Unix()

	appendEvent(Event{TS: now - 10, Ev: "UserPromptSubmit", SID: "alive-fb", PID: os.Getpid(), CWD: "/r/a", Text: "live"})
	appendEvent(Event{TS: now - 10, Ev: "UserPromptSubmit", SID: "dead-fb", PID: 999999, CWD: "/r/d", Text: "dead"})

	ss, err := liveSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 1 || ss[0].SID != "alive-fb" || ss[0].PID != os.Getpid() {
		t.Fatalf("liveSessions fallback PID = %+v, want only alive-fb", ss)
	}
}

func TestAgySubagentTranscript(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	subMsg := write("sub-msg.jsonl", `{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-30T10:30:31Z sender=parent-1 priority=HIGH content=Audit repo\n</SYSTEM_MESSAGE>"}`+"\n")
	if sub, known := agySubagentTranscript(subMsg); !sub || !known {
		t.Errorf("sub-msg: got (%v, %v), want (true, true)", sub, known)
	}

	subNoUser := write("sub-nouser.jsonl", "{\"step_index\":0,\"source\":\"SYSTEM\",\"type\":\"SYSTEM_MESSAGE\",\"content\":\"internal task\"}\n{\"step_index\":1,\"source\":\"MODEL\",\"type\":\"PLANNER_RESPONSE\",\"content\":\"working\"}\n")
	if sub, known := agySubagentTranscript(subNoUser); !sub || !known {
		t.Errorf("sub-nouser: got (%v, %v), want (true, true)", sub, known)
	}

	// Parent session starts with USER_INPUT and later receives a subagent reply SYSTEM_MESSAGE.
	parent := write("parent.jsonl", "{\"step_index\":0,\"source\":\"USER_EXPLICIT\",\"type\":\"USER_INPUT\",\"content\":\"<USER_REQUEST>\\nimprove console\\n</USER_REQUEST>\"}\n{\"step_index\":1,\"source\":\"SYSTEM\",\"type\":\"SYSTEM_MESSAGE\",\"content\":\"[Message] sender=sub-1 content=done\"}\n")
	if sub, known := agySubagentTranscript(parent); sub || !known {
		t.Errorf("parent: got (%v, %v), want (false, true)", sub, known)
	}

	// Normal session with a SessionStart-injected SYSTEM_MESSAGE before USER_INPUT.
	withHookMsg := write("hook-msg.jsonl", "{\"step_index\":0,\"source\":\"SYSTEM\",\"type\":\"SYSTEM_MESSAGE\",\"content\":\"Welcome!\"}\n{\"step_index\":1,\"source\":\"USER_EXPLICIT\",\"type\":\"USER_INPUT\",\"content\":\"hello\"}\n")
	if sub, known := agySubagentTranscript(withHookMsg); sub || !known {
		t.Errorf("hook-msg: got (%v, %v), want (false, true)", sub, known)
	}

	// Missing or empty transcript is not yet decisive.
	if sub, known := agySubagentTranscript(filepath.Join(dir, "missing.jsonl")); sub || known {
		t.Errorf("missing: got (%v, %v), want (false, false)", sub, known)
	}
	empty := write("empty.jsonl", "")
	if sub, known := agySubagentTranscript(empty); sub || known {
		t.Errorf("empty: got (%v, %v), want (false, false)", sub, known)
	}
}

func TestAgySubagentFilteredInHookAndLiveSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	// Simulate hook subprocess where ANTIGRAVITY_ROOT_CONVERSATION_ID is unset.
	t.Setenv("ANTIGRAVITY_ROOT_CONVERSATION_ID", "")
	t.Setenv("TERM_PROGRAM", "")

	parentTP := filepath.Join(home, "parent.jsonl")
	subTP := filepath.Join(home, "sub.jsonl")
	os.WriteFile(parentTP, []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\nparent prompt\n</USER_REQUEST>"}`+"\n"), 0o600)
	os.WriteFile(subTP, []byte(`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-30T10:30:31Z sender=parent-conv content=audit\n</SYSTEM_MESSAGE>"}`+"\n"), 0o600)

	// Subagent hook calls must emit {} and write no events.
	for _, payload := range []string{
		`{"hookEventName":"SessionStart","conversationId":"sub-conv","cwd":"/r/app","transcriptPath":` + strconv.Quote(subTP) + `}`,
		`{"hookEventName":"PreInvocation","conversationId":"sub-conv","cwd":"/r/app","invocationNum":0,"transcriptPath":` + strconv.Quote(subTP) + `}`,
		`{"hookEventName":"Stop","conversationId":"sub-conv","cwd":"/r/app","terminationReason":"NO_TOOL_CALL","transcriptPath":` + strconv.Quote(subTP) + `}`,
	} {
		var out bytes.Buffer
		handleHook([]string{"agy"}, strings.NewReader(payload), &out)
		if out.String() != "{}\n" {
			t.Fatalf("agy subagent stdout = %q, want {}\n", out.String())
		}
	}
	evs, err := readEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("expected subagent hooks to write no events, got %+v", evs)
	}

	// Even if a subagent's SessionStart was logged before its transcript existed,
	// liveSessions must filter it out while keeping the parent sharing the same PID.
	now := time.Now().Unix()
	pid := os.Getpid()
	appendEvent(Event{TS: now - 10, Ev: "UserPromptSubmit", SID: "parent-conv", Agent: "agy", PID: pid, CWD: "/r/app", Path: parentTP, Text: "parent prompt"})
	appendEvent(Event{TS: now - 5, Ev: "SessionStart", SID: "sub-leaked", Agent: "agy", PID: pid, CWD: "/r/app", Path: subTP})

	ss, err := liveSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 1 || ss[0].SID != "parent-conv" || ss[0].Title != "parent prompt" {
		t.Fatalf("liveSessions = %+v, want only parent-conv", ss)
	}
}

func TestClaudeRegistryDiscovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	t.Setenv("TERM_PROGRAM", "ghostty")

	origScan, origTTY := scanAgyFn, ttyOfFn
	scanAgyFn = func() []discoveredAgy { return nil }
	ttyOfFn = func(pid int) string { return "/dev/ttys042" }
	t.Cleanup(func() {
		scanAgyFn, ttyOfFn = origScan, origTTY
	})

	os.MkdirAll(filepath.Join(home, ".claude", "sessions"), 0o700)
	now := time.Now().Unix()
	me := os.Getpid()

	// Write a transcript for "disc-busy" so title comes from the transcript.
	projDir := filepath.Join(home, ".claude", "projects", "-repos-app-one")
	os.MkdirAll(projDir, 0o700)
	os.WriteFile(filepath.Join(projDir, "disc-busy.jsonl"),
		[]byte(`{"type":"ai-title","aiTitle":"Fix billing race","sessionId":"disc-busy"}`+"\n"), 0o600)

	writeReg := func(file string, m map[string]any) {
		b, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(home, ".claude", "sessions", file), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeReg("1.json", map[string]any{
		"sessionId": "disc-busy", "pid": me, "cwd": "/repos/app.one",
		"status": "busy", "statusUpdatedAt": (now - 5) * 1000,
	})
	writeReg("2.json", map[string]any{
		"sessionId": "disc-idle", "pid": me, "cwd": "/repos/app_two",
		"name": "Named idle session", "status": "idle", "updatedAt": (now - 20) * 1000,
	})
	writeReg("3.json", map[string]any{
		"sessionId": "disc-dead", "pid": 999999, "cwd": "/repos/dead",
		"status": "idle", "statusUpdatedAt": now * 1000,
	})
	writeReg("4.json", map[string]any{
		"sessionId": "stale-live", "pid": me, "cwd": "/repos/old",
		"status": "idle", "statusUpdatedAt": (now - 36000) * 1000,
	})

	// Stale (>6h) session in events.jsonl with tmux Pane; must stay alive via registry.
	appendEvent(Event{TS: now - 36000, Ev: "Stop", SID: "stale-live", CWD: "/repos/old", Pane: "%7", Text: "long ago"})
	// Standalone Seen for a discovered session must not materialize a blank ghost session.
	appendEvent(Event{TS: now, Ev: "Seen", SID: "disc-idle"})
	appendEvent(Event{TS: now, Ev: "Seen", SID: "ghost-only"})

	ss, err := liveSessions()
	if err != nil {
		t.Fatal(err)
	}
	bySID := map[string]Session{}
	for _, s := range ss {
		bySID[s.SID] = s
	}
	if len(bySID) != 3 {
		t.Fatalf("got %d sessions (%+v), want 3", len(bySID), ss)
	}
	if s := bySID["disc-busy"]; s.State != "working" || s.Title != "Fix billing race" || s.Ghostty != "/dev/ttys042" || s.Agent != "claude" {
		t.Errorf("disc-busy mismatch: %+v", s)
	}
	if s := bySID["disc-idle"]; s.State != "idle" || s.Title != "Named idle session" || s.CWD != "/repos/app_two" || s.Ghostty != "/dev/ttys042" {
		t.Errorf("disc-idle mismatch: %+v", s)
	}
	if s := bySID["stale-live"]; s.State != "idle" || s.Pane != "%7" || s.Ghostty != "" {
		t.Errorf("stale-live should keep hook metadata and not overwrite tmux with Ghostty: %+v", s)
	}

	// Non-ghostty terminals must not populate Ghostty on discovered sessions.
	t.Setenv("TERM_PROGRAM", "iTerm.app")
	ss, err = liveSessions()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range ss {
		if s.Ghostty != "" {
			t.Errorf("unexpected Ghostty %q on %s when TERM_PROGRAM=iTerm.app", s.Ghostty, s.SID)
		}
	}
}

func TestParseAgyPSAndLsof(t *testing.T) {
	psOut := []byte(`  101 ttys010  agy
  102 ttys011  /opt/homebrew/bin/agy
  103 ??       -agy
  104 ttys012  /Applications/Google Chrome.app/Contents/MacOS/Google Chrome
  105 ttys013  claude
`)
	ttys := parseAgyPS(psOut)
	wantTTYs := map[int]string{101: "/dev/ttys010", 102: "/dev/ttys011", 103: ""}
	if len(ttys) != len(wantTTYs) {
		t.Fatalf("parseAgyPS got %v, want %v", ttys, wantTTYs)
	}
	for pid, want := range wantTTYs {
		if ttys[pid] != want {
			t.Errorf("pid %d tty = %q, want %q", pid, ttys[pid], want)
		}
	}

	home := t.TempDir()
	appDir := filepath.Join(home, ".gemini", "antigravity-cli")
	logsDir1 := filepath.Join(appDir, "brain", "conv-compact", ".system_generated", "logs")
	logsDir2 := filepath.Join(appDir, "brain", "conv-full", ".system_generated", "logs")
	os.MkdirAll(logsDir1, 0o700)
	os.MkdirAll(logsDir2, 0o700)
	tp1 := filepath.Join(logsDir1, "transcript.jsonl")
	tp2 := filepath.Join(logsDir2, "transcript_full.jsonl")
	os.WriteFile(tp1, []byte("{}\n"), 0o600)
	os.WriteFile(tp2, []byte("{}\n"), 0o600)

	lsofOut := strings.Join([]string{
		"p101",
		"fcwd",
		"n/repos/alpha",
		"f12",
		"n" + filepath.Join(appDir, "presence", "conv-compact.lock"),
		"f13",
		"n" + filepath.Join(appDir, "presence", "conv-compact.lock"), // duplicate fd
		"p102",
		"fcwd",
		"n/repos/beta",
		"f12",
		"n" + filepath.Join(appDir, "presence", "conv-full.lock"),
		"p103",
		"fcwd",
		"n/repos/fresh",
		"f9",
		"n" + filepath.Join(appDir, "config.json"), // matches $HOME/.gemini/, no lock yet
		"p104",
		"fcwd",
		"n/repos/other-home",
		"f12",
		"n/other/home/.gemini/antigravity-cli/presence/foreign.lock", // different $HOME: ignored
	}, "\n") + "\n"

	geminiPrefix := filepath.Join(home, ".gemini") + string(filepath.Separator)
	disc := parseAgyLsof([]byte(lsofOut), ttys, geminiPrefix)
	if len(disc) != 3 {
		t.Fatalf("parseAgyLsof got %d entries (%+v), want 3", len(disc), disc)
	}
	if disc[0].PID != 101 || disc[0].SID != "conv-compact" || disc[0].CWD != "/repos/alpha" || disc[0].TTY != "/dev/ttys010" || disc[0].Path != tp1 || disc[0].Updated == 0 {
		t.Errorf("disc[0] mismatch: %+v", disc[0])
	}
	if disc[1].PID != 102 || disc[1].SID != "conv-full" || disc[1].Path != tp2 || disc[1].TTY != "/dev/ttys011" {
		t.Errorf("disc[1] mismatch: %+v", disc[1])
	}
	if disc[2].PID != 103 || disc[2].SID != "" || disc[2].CWD != "/repos/fresh" || disc[2].TTY != "" {
		t.Errorf("disc[2] mismatch: %+v", disc[2])
	}
}

func TestAgyDiscoveryInLiveSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	t.Setenv("TERM_PROGRAM", "ghostty")

	dir := t.TempDir()
	writeTP := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	discTP := writeTP("disc.jsonl", `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\nscan active agy\n</USER_REQUEST>"}`+"\n")
	subTP := writeTP("sub.jsonl", `{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"[Message] sender=disc-agy content=worker"}`+"\n")
	newTP := writeTP("new.jsonl", `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\nafter slash new\n</USER_REQUEST>"}`+"\n")
	staleTP := writeTP("stale.jsonl", `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\novernight session\n</USER_REQUEST>"}`+"\n")

	now := time.Now().Unix()
	me := os.Getpid()

	// Hook-tracked session whose process switched to conv-new (/new): conv-old should drop.
	appendEvent(Event{TS: now - 100, Ev: "Stop", SID: "conv-old", Agent: "agy", PID: me, CWD: "/repos/switched", Text: "old"})
	// Stale (>6h) hook-tracked session still holding its presence lock: should stay alive.
	appendEvent(Event{TS: now - 36000, Ev: "Stop", SID: "conv-stale-agy", Agent: "agy", PID: me, CWD: "/repos/stale", Path: staleTP})

	origScan := scanAgyFn
	scanAgyFn = func() []discoveredAgy {
		return []discoveredAgy{
			{PID: me, SID: "disc-agy", CWD: "/repos/disc", TTY: "/dev/ttys020", Path: discTP, Updated: now - 30},
			{PID: me, SID: "disc-sub", CWD: "/repos/disc", TTY: "/dev/ttys020", Path: subTP, Updated: now - 25},
			{PID: me, SID: "conv-new", CWD: "/repos/switched", TTY: "/dev/ttys021", Path: newTP, Updated: now - 10},
			{PID: me, SID: "conv-stale-agy", CWD: "/repos/stale", TTY: "/dev/ttys022", Path: staleTP, Updated: now - 36000},
			{PID: me, SID: "", CWD: "/repos/dup-lockless", TTY: "/dev/ttys020"},      // same PID already tracked -> deduped
			{PID: 55555, SID: "", CWD: "/repos/brand-new", TTY: "/dev/ttys023"},     // fresh PID with no lock yet
		}
	}
	t.Cleanup(func() { scanAgyFn = origScan })

	ss, err := liveSessions()
	if err != nil {
		t.Fatal(err)
	}
	bySID := map[string]Session{}
	for _, s := range ss {
		bySID[s.SID] = s
	}
	if _, ok := bySID["disc-sub"]; ok {
		t.Errorf("subagent disc-sub should have been skipped: %+v", bySID["disc-sub"])
	}
	if _, ok := bySID["conv-old"]; ok {
		t.Errorf("superseded conv-old should have been dropped when PID locked conv-new: %+v", bySID["conv-old"])
	}
	if _, ok := bySID["agy-pid-"+strconv.Itoa(me)]; ok {
		t.Errorf("lockless duplicate for already-seen PID should be skipped")
	}
	if len(bySID) != 4 {
		t.Fatalf("got %d sessions (%+v), want 4", len(bySID), ss)
	}
	if s := bySID["disc-agy"]; s.Title != "scan active agy" || s.State != "idle" || s.Ghostty != "/dev/ttys020" || s.Updated != now-30 {
		t.Errorf("disc-agy mismatch: %+v", s)
	}
	if s := bySID["conv-new"]; s.Title != "after slash new" || s.Ghostty != "/dev/ttys021" {
		t.Errorf("conv-new mismatch: %+v", s)
	}
	if s := bySID["conv-stale-agy"]; s.Title != "overnight session" || s.Ghostty != "/dev/ttys022" {
		t.Errorf("conv-stale-agy mismatch: %+v", s)
	}
	if s := bySID["agy-pid-55555"]; s.CWD != "/repos/brand-new" || s.State != "idle" || s.Ghostty != "/dev/ttys023" {
		t.Errorf("agy-pid-55555 mismatch: %+v", s)
	}
}

func TestCustomTitlesPersistenceAndLiveSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)

	origScan := scanAgyFn
	t.Cleanup(func() { scanAgyFn = origScan })

	dir := t.TempDir()
	claudeTP := filepath.Join(dir, "claude.jsonl")
	os.WriteFile(claudeTP, []byte(`{"type":"custom-title","customTitle":"claude original","sessionId":"c-1"}`+"\n"), 0o600)
	agyTP := filepath.Join(dir, "agy.jsonl")
	os.WriteFile(agyTP, []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\nagy original\n</USER_REQUEST>"}`+"\n"), 0o600)

	now := time.Now().Unix()
	me := os.Getpid()
	appendEvent(Event{TS: now - 5, Ev: "Stop", SID: "c-1", PID: me, CWD: "/r/claude", Path: claudeTP})
	scanAgyFn = func() []discoveredAgy {
		return []discoveredAgy{
			{PID: me, SID: "a-1", CWD: "/r/agy", Path: agyTP, Updated: now - 3},
		}
	}

	if err := setCustomTitle("c-1", "  billing   cleanup \n"); err != nil {
		t.Fatal(err)
	}
	if err := setCustomTitle("a-1", "tui rename"); err != nil {
		t.Fatal(err)
	}

	ss, err := liveSessions()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range ss {
		got[s.SID] = s.Title
	}
	if got["c-1"] != "billing cleanup" || got["a-1"] != "tui rename" {
		t.Fatalf("custom titles not applied: %v", got)
	}

	// Clearing a custom title restores the automatic title from the transcript.
	if err := setCustomTitle("c-1", "   "); err != nil {
		t.Fatal(err)
	}
	ss, err = liveSessions()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range ss {
		if s.SID == "c-1" && s.Title != "claude original" {
			t.Errorf("reset c-1 title = %q, want %q", s.Title, "claude original")
		}
		if s.SID == "a-1" && s.Title != "tui rename" {
			t.Errorf("a-1 title changed unexpectedly: %q", s.Title)
		}
	}
}

func TestTUIRenameSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)

	origScan := scanAgyFn
	scanAgyFn = func() []discoveredAgy { return nil }
	t.Cleanup(func() { scanAgyFn = origScan })

	now := time.Now().Unix()
	me := os.Getpid()
	appendEvent(Event{TS: now - 10, Ev: "UserPromptSubmit", SID: "s1", Agent: "agy", PID: me, CWD: "/r/solo", Text: "auto prompt"})

	m := model{
		width:  90,
		height: 20,
		open:   map[string]bool{},
		cfg:    config{Idle: "both", Sound: "Glass"},
		sessions: []Session{
			{SID: "g1", CWD: "/r/luna", Title: "first", State: "blocked", Updated: now},
			{SID: "g2", CWD: "/r/luna", Title: "second", State: "working", Updated: now - 5},
			{SID: "s1", Agent: "agy", PID: me, CWD: "/r/solo", Title: "auto prompt", State: "working", Updated: now - 10},
		},
	}

	// 1. Pressing 'r' on a collapsed group header hints to expand instead of opening rename mode.
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	m = next.(model)
	if m.rename != nil || !strings.Contains(m.msg, "expand group") {
		t.Fatalf("collapsed group rename: rename=%+v msg=%q", m.rename, m.msg)
	}

	// Expanded group header hints to select a session.
	m.open["luna"] = true
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	m = next.(model)
	if m.rename != nil || !strings.Contains(m.msg, "select a session") {
		t.Fatalf("expanded group rename: rename=%+v msg=%q", m.rename, m.msg)
	}

	// 2. Select solo session, press 'r', edit, and cancel with Esc.
	m.open["luna"] = false
	m.cursor = 1 // s1
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	m = next.(model)
	if m.rename == nil || m.rename.value() != "auto prompt" {
		t.Fatalf("expected prefilled rename prompt, got %+v", m.rename)
	}
	if !strings.Contains(m.View(), "Rename: ") {
		t.Fatalf("expected Rename prompt in view:\n%s", m.View())
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(" extra")})
	m = next.(model)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)
	if m.rename != nil {
		t.Fatal("expected Esc to cancel rename")
	}
	if got := loadCustomTitles()["s1"]; got != "" {
		t.Fatalf("canceled rename should not persist, got %q", got)
	}

	// 3. Mouse click cancels rename mode.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	m = next.(model)
	next, _ = m.Update(tea.MouseMsg{X: 5, Y: headerLines, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
	m = next.(model)
	if m.rename != nil {
		t.Fatal("expected mouse click to cancel rename")
	}

	// 4. Rename with Ctrl+U, typing, Space, Left/Backspace, and Enter.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	m = next.(model)
	for _, km := range []tea.KeyMsg{
		{Type: tea.KeyCtrlU},
		{Type: tea.KeyRunes, Runes: []rune("auth")},
		{Type: tea.KeySpace},
		{Type: tea.KeyRunes, Runes: []rune("fixx")},
		{Type: tea.KeyBackspace},
	} {
		next, _ = m.Update(km)
		m = next.(model)
	}
	if m.rename.value() != "auth fix" {
		t.Fatalf("rename buffer = %q, want %q", m.rename.value(), "auth fix")
	}

	// Narrow widths with a long input must never wrap any line in rename mode.
	m.rename.insert([]rune(" — a very long custom session title to test horizontal scrolling"))
	for _, innerW := range []int{6, 10, 20} {
		if gotW := lipgloss.Width(m.rename.render(innerW)); gotW > innerW {
			t.Errorf("rename.render(%d) width = %d > %d", innerW, gotW, innerW)
		}
	}
	for _, w := range []int{30, 40, 55, 80, 100} {
		m.width = w
		viewLines := strings.Split(m.View(), "\n")
		if len(viewLines) != m.height {
			t.Errorf("rename width %d: got %d lines, want %d", w, len(viewLines), m.height)
		}
		for i, ln := range viewLines {
			if lipgloss.Width(ln) > w {
				t.Errorf("rename width %d line %d wrapped (%d > %d): %q", w, i, lipgloss.Width(ln), w, ln)
			}
		}
	}

	// Trim back to "auth fix" and confirm with Enter.
	m.width = 90
	m.rename.runes = []rune("auth fix")
	m.rename.pos = len(m.rename.runes)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if m.rename != nil || m.msgErr || !strings.Contains(m.msg, "renamed solo") || cmd == nil {
		t.Fatalf("after Enter: rename=%+v msg=%q err=%v cmd=%v", m.rename, m.msg, m.msgErr, cmd)
	}
	if got := loadCustomTitles()["s1"]; got != "auth fix" {
		t.Fatalf("persisted title = %q, want %q", got, "auth fix")
	}
	// Reload message carries the custom title from liveSessions().
	reloaded := cmd().(sessionsMsg)
	next, _ = m.Update(reloaded)
	m = next.(model)
	if len(m.sessions) != 1 || m.sessions[0].Title != "auth fix" {
		t.Fatalf("reloaded sessions = %+v, want s1 titled 'auth fix'", m.sessions)
	}

	// 5. Submitting empty input resets back to the automatic title.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	m = next.(model)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m = next.(model)
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if m.rename != nil || m.msgErr || !strings.Contains(m.msg, "reset title") || cmd == nil {
		t.Fatalf("after reset Enter: rename=%+v msg=%q err=%v cmd=%v", m.rename, m.msg, m.msgErr, cmd)
	}
	if got := loadCustomTitles()["s1"]; got != "" {
		t.Fatalf("expected custom title to be removed, got %q", got)
	}
	reloaded = cmd().(sessionsMsg)
	if len(reloaded) != 1 || reloaded[0].Title != "auto prompt" {
		t.Fatalf("reloaded after reset = %+v, want 'auto prompt'", reloaded)
	}
}
