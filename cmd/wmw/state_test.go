package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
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
