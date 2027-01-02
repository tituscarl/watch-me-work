package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

const (
	// projW is the max PROJECT column width; the title takes what the fixed columns leave.
	projW = 32
	// Layout geometry: 3-line header (bar, divider, blank) + 5-line pinned footer
	// (divider, detail 1, detail 2, settings, legend).
	headerLines = 3
	footerLines = 5
)

var (
	stateStyle = map[string]lipgloss.Style{
		"blocked": lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "160", Dark: "203"}).Bold(true),
		"failed":  lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "127", Dark: "170"}).Bold(true),
		"working": lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "136", Dark: "220"}), // yellow, kept clear of Claude's orange ✳
		"idle":    lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "28", Dark: "78"}),
	}
	dim    = lipgloss.NewStyle().Faint(true)
	bold   = lipgloss.NewStyle().Bold(true)
	plain  = lipgloss.NewStyle()
	unread = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "26", Dark: "75"}).Bold(true)
	cursor = lipgloss.NewStyle().Reverse(true)
	barBg  = lipgloss.AdaptiveColor{Light: "254", Dark: "237"} // selected row
	// braille spinner for working, one frame per 100ms redraw
	spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
)

// stateGlyph gives each state its own shape as well as its color, so blocked
// and idle stay apart for anyone who can't tell red from green.
func stateGlyph(state string) (string, lipgloss.Style) {
	g := "●"
	switch state {
	case "blocked":
		g = "▲"
	case "failed":
		g = "✖"
	case "working":
		g = spinner[time.Now().UnixMilli()/100%int64(len(spinner))]
	}
	return g, stateStyle[state]
}

type (
	tickMsg     time.Time
	sessionsMsg []Session
	jumpMsg     string
	stopMsg     struct {
		text string
		err  bool
	}
)

type stopConfirm struct {
	project  string
	isGroup  bool
	sessions []Session
	pids     []int
	comms    []string
	shared   int
	noPID    int
}

func (c stopConfirm) prompt() string {
	var base string
	if c.isGroup {
		total := len(c.sessions) + c.noPID
		if c.noPID > 0 {
			base = fmt.Sprintf("Stop %d/%d sessions in %s (%d no PID)", len(c.sessions), total, c.project, c.noPID)
		} else {
			base = fmt.Sprintf("Stop %d sessions in %s", len(c.sessions), c.project)
		}
	} else {
		pid := c.pids[0]
		if comm := c.comms[0]; comm != "" {
			base = fmt.Sprintf("Stop %s (%s, pid %d)", c.project, comm, pid)
		} else {
			base = fmt.Sprintf("Stop %s (pid %d)", c.project, pid)
		}
	}
	if c.shared == 1 {
		base += " — shared with 1 other session"
	} else if c.shared > 1 {
		base += fmt.Sprintf(" — shared with %d other sessions", c.shared)
	}
	return base + "? [y/N]"
}

type renamePrompt struct {
	sid     string
	project string
	runes   []rune
	pos     int
}

func (p *renamePrompt) value() string {
	return strings.Join(strings.Fields(string(p.runes)), " ")
}

func (p *renamePrompt) insert(rs []rune) {
	var clean []rune
	for _, r := range rs {
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			clean = append(clean, ' ')
		case r < 0x20 || r == 0x7f:
			continue
		default:
			clean = append(clean, r)
		}
	}
	if len(clean) == 0 {
		return
	}
	p.runes = slices.Insert(p.runes, p.pos, clean...)
	p.pos += len(clean)
}

func (p *renamePrompt) backspace() {
	if p.pos <= 0 {
		return
	}
	p.runes = slices.Delete(p.runes, p.pos-1, p.pos)
	p.pos--
}

func (p *renamePrompt) deleteAt() {
	if p.pos >= len(p.runes) {
		return
	}
	p.runes = slices.Delete(p.runes, p.pos, p.pos+1)
}

func (p *renamePrompt) deleteWord() {
	i := p.pos
	for i > 0 && p.runes[i-1] == ' ' {
		i--
	}
	for i > 0 && p.runes[i-1] != ' ' {
		i--
	}
	if i < p.pos {
		p.runes = slices.Delete(p.runes, i, p.pos)
		p.pos = i
	}
}

func (p *renamePrompt) handleKey(msg tea.KeyMsg) (done, canceled, quit bool) {
	switch msg.Type {
	case tea.KeyCtrlC:
		return false, false, true
	case tea.KeyEsc:
		return false, true, false
	case tea.KeyEnter:
		return true, false, false
	case tea.KeyBackspace:
		p.backspace()
	case tea.KeyDelete, tea.KeyCtrlD:
		p.deleteAt()
	case tea.KeyLeft, tea.KeyCtrlB:
		if p.pos > 0 {
			p.pos--
		}
	case tea.KeyRight, tea.KeyCtrlF:
		if p.pos < len(p.runes) {
			p.pos++
		}
	case tea.KeyHome, tea.KeyCtrlA:
		p.pos = 0
	case tea.KeyEnd, tea.KeyCtrlE:
		p.pos = len(p.runes)
	case tea.KeyCtrlU:
		p.runes = append([]rune(nil), p.runes[p.pos:]...)
		p.pos = 0
	case tea.KeyCtrlK:
		p.runes = append([]rune(nil), p.runes[:p.pos]...)
	case tea.KeyCtrlW:
		p.deleteWord()
	case tea.KeySpace:
		p.insert([]rune{' '})
	case tea.KeyRunes:
		p.insert(msg.Runes)
	}
	return false, false, false
}

// render draws the inline rename prompt clipped to innerW display cells,
// scrolling the input window horizontally so the cursor stays visible.
func (p renamePrompt) render(innerW int) string {
	const prefix = "Rename: "
	labelW := lipgloss.Width(prefix)
	if innerW <= labelW+1 {
		return unread.Render(fitText("Rename:", innerW))
	}
	fieldW := innerW - labelW

	curText := " "
	if p.pos < len(p.runes) {
		curText = string(p.runes[p.pos])
	}
	curW := lipgloss.Width(curText)
	if curW > fieldW {
		return unread.Render(prefix) + cursor.Render(" ")
	}

	// Keep the cursor visible by advancing start until runes[start:pos] + cursor fit.
	start := 0
	beforeW := 0
	for i := 0; i < p.pos; i++ {
		beforeW += lipgloss.Width(string(p.runes[i]))
	}
	for start < p.pos && beforeW+curW > fieldW {
		beforeW -= lipgloss.Width(string(p.runes[start]))
		start++
	}

	used := beforeW + curW
	end := min(len(p.runes), p.pos+1)
	for end < len(p.runes) {
		rw := lipgloss.Width(string(p.runes[end]))
		if used+rw > fieldW {
			break
		}
		used += rw
		end++
	}

	var b strings.Builder
	b.WriteString(unread.Render(prefix))
	if start < p.pos {
		b.WriteString(string(p.runes[start:p.pos]))
	}
	b.WriteString(cursor.Render(curText))
	if p.pos+1 < end {
		b.WriteString(string(p.runes[p.pos+1 : end]))
	}
	return b.String()
}

type model struct {
	sessions  []Session
	open      map[string]bool // expanded project groups
	sel       string          // key of the row under the cursor; rows move as states change
	cursor    int
	top       int // first visible row index when list exceeds terminal height
	width     int
	height    int
	msg       string
	msgErr    bool
	confirm   *stopConfirm
	rename    *renamePrompt
	cfg       config
	lastLoad  time.Time // reload is slower than the redraw, see Update
	lastFocus time.Time
}

// version is the module version go install stamped in, "(devel)" for a plain go build
// outside a tagged checkout.
func version() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		return bi.Main.Version
	}
	return "unknown"
}

// bodyHeight returns the number of lines reserved for the session list.
// When terminal height is known, the footer is pinned to the bottom; otherwise
// it sizes tightly around the rows.
func (m model) bodyHeight(total int) int {
	if m.height > 0 {
		return max(1, m.height-headerLines-footerLines)
	}
	return max(1, total)
}

// maxVisibleRows returns how many session rows can be shown at once.
func (m model) maxVisibleRows(total int) int {
	return min(total, m.bodyHeight(total))
}

// projWidth scales the PROJECT column down on narrow splits so rows never wrap.
func (m model) projWidth() int {
	w := max(24, m.width)
	return min(projW, max(10, w/3))
}

// settingsRow is the screen line of the idle/sound settings bar, kept in one
// place so View draws it where Update expects clicks.
func (m model) settingsRow() int {
	// header (3) + body + footer divider (1) + detail lines (2)
	return headerLines + m.bodyHeight(len(m.rows())) + 3
}

// settingsHitRanges returns [start, end) display columns for "idle: ..." and
// "sound: ..." on settingsRow.
func (m model) settingsHitRanges() (idleStart, idleEnd, soundStart, soundEnd int) {
	idleStart = 2 // 2-space left margin
	idleEnd = idleStart + lipgloss.Width("idle: "+m.cfg.Idle)
	soundStart = idleEnd + lipgloss.Width(" · ")
	soundEnd = soundStart + lipgloss.Width("sound: "+m.cfg.Sound)
	return
}

func (m *model) cycleIdle() {
	i := slices.Index(notifyStyles, m.cfg.Idle)
	m.cfg.Idle = notifyStyles[(i+1)%len(notifyStyles)]
	m.save()
}

// cycleSound steps through the system sounds and previews the new one.
// A custom file path in the config restarts from the first system sound.
func (m *model) cycleSound() {
	names := systemSounds()
	if len(names) == 0 {
		return
	}
	m.cfg.Sound = names[(slices.Index(names, m.cfg.Sound)+1)%len(names)]
	playSound(m.cfg.Sound)
	m.save()
}

func (m *model) save() {
	if err := saveConfig(m.cfg); err != nil {
		m.msg = "could not save config: " + err.Error()
		m.msgErr = true
	}
}

// row is one visible line: a lone session, a project header, or a child under one.
type row struct {
	key     string // SID, or "grp:"+project for a header
	project string
	s       Session // the session, or the most urgent one for a header
	n       int     // sessions in the group, >1 marks a header
	child   bool
	unread  bool // the session, or any session in the group
}

// rows groups sessions by project, keeping the urgency order fold gave us.
func (m model) rows() []row {
	var order []string
	groups := map[string][]Session{}
	for _, s := range m.sessions {
		p := s.Project()
		if _, seen := groups[p]; !seen {
			order = append(order, p)
		}
		groups[p] = append(groups[p], s)
	}
	var out []row
	for _, p := range order {
		ss := groups[p]
		if len(ss) == 1 {
			out = append(out, row{key: ss[0].SID, project: p, s: ss[0], unread: ss[0].Unread})
			continue
		}
		hdr := row{key: "grp:" + p, project: p, s: ss[0], n: len(ss)}
		for _, s := range ss {
			hdr.unread = hdr.unread || s.Unread
			if s.Updated > hdr.s.Updated {
				hdr.s.Updated = s.Updated
			}
		}
		out = append(out, hdr)
		if m.open[p] {
			for _, s := range ss {
				out = append(out, row{key: s.SID, project: p, s: s, child: true, unread: s.Unread})
			}
		}
	}
	return out
}

func runTUI() error {
	// ponytail: last TUI to start owns the pid file; closing it silences
	// notifications even if another one is still open
	os.MkdirAll(filepath.Dir(tuiPidPath()), 0o700)
	os.WriteFile(tuiPidPath(), []byte(strconv.Itoa(os.Getpid())), 0o600)
	defer os.Remove(tuiPidPath())
	_, err := tea.NewProgram(model{width: 80, open: map[string]bool{}, cfg: loadConfig()}, tea.WithAltScreen(), tea.WithMouseAllMotion()).Run()
	return err
}

func reload() tea.Msg {
	ss, _ := liveSessions()
	return sessionsMsg(ss)
}

// seenIfFocused clears the dot on a session you switched to yourself. The hook
// only catches the case where you were already on it when it stopped.
// ponytail: one osascript per unread session every 2s. If that gets heavy, ask
// the terminal for its front session once and compare against all of them.
func seenIfFocused(ss []Session) tea.Cmd {
	return func() tea.Msg {
		for _, s := range ss {
			if s.Unread && focused(Event{Pane: s.Pane, ITerm: s.ITerm, Ghostty: s.Ghostty}) {
				appendEvent(Event{TS: time.Now().Unix(), Ev: "Seen", SID: s.SID})
			}
		}
		return nil
	}
}

func tick() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m model) Init() tea.Cmd { return tea.Batch(reload, tick()) }

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tickMsg:
		// the animation wants a 100ms redraw, the session list does not; reading
		// the log and stat-ing every pid that often is pure waste
		if t := time.Time(msg); t.Sub(m.lastLoad) >= 500*time.Millisecond {
			m.lastLoad = t
			if t.Sub(m.lastFocus) >= 2*time.Second {
				m.lastFocus = t
				return m, tea.Batch(reload, tick(), seenIfFocused(m.sessions))
			}
			return m, tea.Batch(reload, tick())
		}
		return m, tick()
	case sessionsMsg:
		m.sessions = msg
		m.cursor = 0
		for i, r := range m.rows() {
			if r.key == m.sel {
				m.cursor = i
			}
		}
	case jumpMsg:
		m.msg = string(msg)
		m.msgErr = m.msg != ""
	case stopMsg:
		m.msg, m.msgErr = msg.text, msg.err
		return m, reload
	case tea.MouseMsg:
		if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft {
			if m.confirm != nil || m.rename != nil {
				m.confirm = nil
				m.rename = nil
				m.msg, m.msgErr = "", false
				return m, nil
			}
			if msg.Y == m.settingsRow() {
				m.msg, m.msgErr = "", false
				iStart, iEnd, sStart, sEnd := m.settingsHitRanges()
				switch {
				case msg.X >= iStart && msg.X < iEnd:
					m.cycleIdle()
				case msg.X >= sStart && msg.X < sEnd:
					m.cycleSound()
				}
				return m, nil
			}
			// session rows start right below headerLines
			rs := m.rows()
			vis := m.maxVisibleRows(len(rs))
			if idx := msg.Y - headerLines; idx >= 0 && idx < vis && m.top+idx < len(rs) {
				m.msg, m.msgErr = "", false
				m.cursor = m.top + idx
				return m.activate()
			}
		}
	case tea.KeyMsg:
		if m.rename != nil {
			done, canceled, quit := m.rename.handleKey(msg)
			switch {
			case quit:
				return m, tea.Quit
			case canceled:
				m.rename = nil
				m.msg, m.msgErr = "", false
				return m, nil
			case done:
				rp := *m.rename
				m.rename = nil
				name := rp.value()
				if err := setCustomTitle(rp.sid, name); err != nil {
					m.msg, m.msgErr = "could not save title: "+err.Error(), true
					return m, nil
				}
				if name == "" {
					m.msg, m.msgErr = "reset title for "+rp.project, false
				} else {
					m.msg, m.msgErr = "renamed "+rp.project, false
					for i := range m.sessions {
						if m.sessions[i].SID == rp.sid {
							m.sessions[i].Title = name
						}
					}
				}
				return m, reload
			default:
				return m, nil
			}
		}
		if m.confirm != nil {
			switch msg.String() {
			case "ctrl+c":
				return m, tea.Quit
			case "y", "Y":
				c := *m.confirm
				m.confirm = nil
				m.msg, m.msgErr = "stopping "+c.project+"…", false
				return m, stopCmd(c)
			default:
				m.confirm = nil
				m.msg, m.msgErr = "", false
				return m, nil
			}
		}
		m.msg, m.msgErr = "", false
		rs := m.rows()
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "j", "down":
			if m.cursor < len(rs)-1 {
				m.cursor++
			}
		case "k", "up":
			if m.cursor > 0 {
				m.cursor--
			}
		case "l", "right":
			if m.cursor < len(rs) && rs[m.cursor].n > 1 && !m.open[rs[m.cursor].project] {
				m.open[rs[m.cursor].project] = true
			}
		case "h", "left":
			if m.cursor < len(rs) {
				r := rs[m.cursor]
				if r.n > 1 && m.open[r.project] {
					m.open[r.project] = false
				} else if r.child {
					m.open[r.project] = false
					m.sel = "grp:" + r.project
					for i, nr := range m.rows() {
						if nr.key == m.sel {
							m.cursor = i
							break
						}
					}
				}
			}
		case "enter", " ":
			return m.activate()
		case "r":
			return m.prepareRename()
		case "x":
			return m.prepareStop()
		case "n":
			m.cycleIdle()
		case "s":
			m.cycleSound()
		}
	}
	rs := m.rows()
	if m.cursor >= len(rs) {
		m.cursor = max(0, len(rs)-1)
	}
	if m.cursor < len(rs) {
		m.sel = rs[m.cursor].key
	}
	m.clampScroll(len(rs))
	return m, nil
}

func (m *model) clampScroll(total int) {
	vis := m.maxVisibleRows(total)
	if m.cursor < m.top {
		m.top = m.cursor
	}
	if m.cursor >= m.top+vis {
		m.top = m.cursor - vis + 1
	}
	if maxTop := max(0, total-vis); m.top > maxTop {
		m.top = maxTop
	}
	if m.top < 0 {
		m.top = 0
	}
}

// activate toggles a project group or focuses a session's terminal.
// The jump runs off the update loop; the AppleScript takes a few hundred ms.
func (m model) activate() (tea.Model, tea.Cmd) {
	rs := m.rows()
	if m.cursor >= len(rs) {
		return m, nil
	}
	r := rs[m.cursor]
	m.sel = r.key
	if r.n > 1 {
		m.open[r.project] = !m.open[r.project]
		return m, nil
	}
	// opening counts as having seen it, whether or not the jump lands
	appendEvent(Event{TS: time.Now().Unix(), Ev: "Seen", SID: r.s.SID})
	return m, tea.Batch(reload, func() tea.Msg { return jumpMsg(jump(r.s)) })
}

func (m model) View() string {
	rs := m.rows()
	w := max(24, m.width)
	now := time.Now().Unix()
	bodyH := m.bodyHeight(len(rs))
	divider := "  " + dim.Render(strings.Repeat("─", max(0, w-4)))

	var lines []string

	// Header (3 lines: title + live counts, divider, blank)
	lines = append(lines, m.renderHeader(w), divider, "")

	// Body (exactly bodyH lines so the footer stays pinned to the bottom)
	if len(rs) == 0 {
		lines = append(lines, "  "+dim.Render(fitText("No active sessions — waiting for Claude Code or agy…", max(1, w-4))))
		for i := 1; i < bodyH; i++ {
			lines = append(lines, "")
		}
	} else {
		pw := m.projWidth()
		vis := min(len(rs), bodyH)
		top := min(m.top, max(0, len(rs)-vis))
		for i := top; i < top+vis; i++ {
			lines = append(lines, m.renderRow(rs, i, pw, w, now))
		}
		for i := vis; i < bodyH; i++ {
			lines = append(lines, "")
		}
	}

	// Pinned footer (5 lines: divider, detail 1, detail 2, settings, legend)
	d1, d2 := m.renderDetails(rs, w)
	lines = append(lines,
		divider,
		d1,
		d2,
		m.renderSettings(w),
		m.renderLegend(w),
	)
	return strings.Join(lines, "\n")
}

func (m model) renderHeader(w int) string {
	left := "  " + bold.Render("wmw")
	leftW := lipgloss.Width(left)

	counts := map[string]int{}
	for _, s := range m.sessions {
		counts[s.State]++
	}
	var parts []string
	for _, st := range []string{"blocked", "failed", "working", "idle"} {
		if counts[st] > 0 {
			g, gs := stateGlyph(st)
			parts = append(parts, gs.Render(g)+" "+dim.Render(fmt.Sprintf("%d %s", counts[st], st)))
		}
	}
	ver := dim.Render(version())
	right := ver
	if len(parts) > 0 {
		summary := strings.Join(parts, dim.Render(" · "))
		if leftW+2+lipgloss.Width(summary)+2+lipgloss.Width(ver)+2 <= w {
			right = summary + "  " + ver
		} else if leftW+2+lipgloss.Width(summary)+2 <= w {
			right = summary
		}
	}
	rightW := lipgloss.Width(right)
	if leftW+1+rightW+2 > w {
		return left
	}
	gap := max(1, w-leftW-rightW-2)
	return left + strings.Repeat(" ", gap) + right
}

func (m model) renderRow(rs []row, i, pw, w int, now int64) string {
	r := rs[i]
	sel := i == m.cursor
	// every segment gets the bar background on the selected row; styling the
	// whole line at once would reset the state color mid-row
	paint := func(st lipgloss.Style, text string) string {
		if sel {
			st = st.Background(barBg)
		}
		return st.Render(text)
	}
	mark, nameStyle := "  ", plain
	if sel {
		mark, nameStyle = "▌ ", bold
	}
	flag := " "
	if r.unread {
		flag = "•"
	}
	dot, dotStyle := stateGlyph(r.s.State)
	age := formatAge(r.s.Updated, now)
	rightRail := ""
	if r.n <= 1 && w >= 56 {
		rightRail = fmt.Sprintf(" %6s %4s  ", r.s.agentName(), age)
	} else if w >= 36 {
		rightRail = fmt.Sprintf(" %4s  ", age)
	}
	rightW := lipgloss.Width(rightRail)

	var line string
	if r.child {
		// children drop the PROJECT column and hang off the header, so the
		// branch leads straight into their own dot and title
		branch := "  ├─ "
		if i+1 >= len(rs) || !rs[i+1].child {
			branch = "  └─ "
		}
		rem := max(0, w-10-rightW-1)
		line = paint(plain, mark) + paint(dim, branch) + paint(dotStyle, dot) + paint(unread, " "+flag)
		if rem > 0 {
			line += paint(plain, " ") + renderDetail(r.s, rem, nameStyle, paint)
		}
		if rightRail != "" {
			line += paint(dim, rightRail)
		}
	} else {
		name := r.project
		switch {
		case r.n > 1 && m.open[r.project]:
			name = fmt.Sprintf("▾ %s (%d)", r.project, r.n)
		case r.n > 1:
			name = fmt.Sprintf("▸ %s (%d)", r.project, r.n)
		}
		name = fitText(name, pw)
		rem := max(0, w-(pw+6)-rightW-1)
		// unread dot sits after the state dot; a header carries it for any child
		line = paint(plain, mark) + paint(nameStyle, name) + paint(plain, " ") +
			paint(dotStyle, dot) + paint(unread, " "+flag)
		if rem > 0 {
			if r.n > 1 {
				summary := ""
				if !m.open[r.project] {
					summary = m.groupSummary(r)
				}
				line += paint(plain, " ") + paint(dim, fitText(summary, rem))
			} else {
				line += paint(plain, " ") + renderDetail(r.s, rem, plain, paint)
			}
		}
		if rightRail != "" {
			line += paint(dim, rightRail)
		}
	}
	if sel {
		line += paint(plain, strings.Repeat(" ", max(0, w-lipgloss.Width(line))))
	}
	return line
}

func (m model) renderDetails(rs []row, w int) (string, string) {
	innerW := max(1, w-4)
	if len(rs) == 0 || m.cursor >= len(rs) {
		if m.rename != nil {
			return "", "  " + m.rename.render(innerW)
		}
		if m.confirm != nil {
			return "", "  " + stateStyle["blocked"].Render(fitText(m.confirm.prompt(), innerW))
		}
		if m.msg != "" {
			st := dim
			if m.msgErr {
				st = stateStyle["blocked"]
			}
			return "", "  " + st.Render(fitText(m.msg, innerW))
		}
		return "", ""
	}
	r := rs[m.cursor]
	meta := []string{r.s.CWD}
	if r.n <= 1 {
		meta = append(meta, r.s.agentName())
		if tn := termName(r.s); tn != "" {
			meta = append(meta, tn)
		}
	}
	d1 := "  " + dim.Render(fitText(strings.Join(meta, " · "), innerW))

	var d2 string
	switch {
	case m.rename != nil:
		d2 = "  " + m.rename.render(innerW)
	case m.confirm != nil:
		d2 = "  " + stateStyle["blocked"].Render(fitText(m.confirm.prompt(), innerW))
	case m.msg != "":
		st := dim
		if m.msgErr {
			st = stateStyle["blocked"]
		}
		d2 = "  " + st.Render(fitText(m.msg, innerW))
	case r.n > 1:
		action := "→ or ↵ to expand"
		if m.open[r.project] {
			action = "← or ↵ to collapse"
		}
		d2 = "  " + dim.Render(fitText(m.groupSummary(r)+" · "+action, innerW))
	case (r.s.State == "blocked" || r.s.State == "failed") && r.s.Note != "":
		g, gs := stateGlyph(r.s.State)
		d2 = "  " + gs.Render(g+" "+fitText(r.s.Note, max(1, innerW-2)))
	case r.s.Prompt != "":
		d2 = "  " + dim.Render(fitText("› "+r.s.Prompt, innerW))
	case r.s.Title != "":
		d2 = "  " + dim.Render(fitText(r.s.Title, innerW))
	}
	return d1, d2
}

func (m model) renderSettings(w int) string {
	left := "  " + dim.Render("idle: ") + m.cfg.Idle + dim.Render(" · sound: ") + m.cfg.Sound
	leftW := lipgloss.Width(left)
	hints := []string{
		"↑↓ move · ↵ jump · ←→ fold · r rename · x stop · n/s notify · q quit",
		"↑↓ · ↵ jump · ←→ fold · r · x stop · n/s · q",
		"↑↓ · ↵ · ←→ · r · x · n/s · q",
	}
	if m.rename != nil {
		hints = []string{
			"↵ save · esc cancel · ctrl+u clear · empty resets",
			"↵ save · esc cancel · empty resets",
			"↵ save · esc cancel",
		}
	}
	for _, hint := range hints {
		if leftW+2+lipgloss.Width(hint)+2 <= w {
			gap := w - leftW - lipgloss.Width(hint) - 2
			return left + strings.Repeat(" ", gap) + dim.Render(hint)
		}
	}
	return left
}

func (m model) renderLegend(w int) string {
	var parts []string
	for _, st := range []string{"working", "blocked", "failed", "idle"} {
		g, gs := stateGlyph(st)
		parts = append(parts, gs.Render(g)+dim.Render(" "+st))
	}
	parts = append(parts, unread.Render("•")+dim.Render(" unread"))
	full := "  " + strings.Join(parts, dim.Render(" · "))
	if lipgloss.Width(full) <= w {
		return full
	}
	// Narrow fallback: glyphs only with short labels or truncated cleanly.
	var compact []string
	for _, st := range []string{"working", "blocked", "failed", "idle"} {
		g, gs := stateGlyph(st)
		compact = append(compact, gs.Render(g))
	}
	compact = append(compact, unread.Render("•"))
	return "  " + strings.Join(compact, " ")
}

func termName(s Session) string {
	switch {
	case s.Pane != "" && s.ITerm != "":
		return "tmux / iTerm2"
	case s.Pane != "":
		return "tmux"
	case s.ITerm != "":
		return "iTerm2"
	case s.Ghostty != "":
		return "Ghostty"
	case s.Term != "":
		return s.Term
	default:
		return ""
	}
}

// renderDetail formats the text column for a session: blocked/failed sessions
// lead with their Note in state color so what needs attention never gets clipped.
func renderDetail(s Session, width int, titleStyle lipgloss.Style, paint func(lipgloss.Style, string) string) string {
	if (s.State == "blocked" || s.State == "failed") && s.Note != "" {
		note := oneLine(s.Note, width)
		noteW := lipgloss.Width(note)
		if noteW >= width || s.Title == "" {
			return paint(stateStyle[s.State], fitText(note, width))
		}
		if rem := width - noteW - 3; rem >= 4 {
			titlePart := fitText(s.Title, rem)
			return paint(stateStyle[s.State], note) + paint(dim, " · "+titlePart)
		}
		return paint(stateStyle[s.State], fitText(note, width))
	}
	return paint(titleStyle, fitText(s.Title, width))
}

// fitText collapses whitespace, truncates to fit width display cells, and pads
// with trailing spaces to exactly width cells so narrow panes never wrap.
func fitText(s string, width int) string {
	if width <= 0 {
		return ""
	}
	s = strings.Join(strings.Fields(s), " ")
	if lipgloss.Width(s) <= width {
		return s + strings.Repeat(" ", width-lipgloss.Width(s))
	}
	if width == 1 {
		return "…"
	}
	var out []rune
	used := 0
	for _, r := range s {
		rw := lipgloss.Width(string(r))
		if used+rw > width-1 {
			break
		}
		out = append(out, r)
		used += rw
	}
	res := string(out) + "…"
	if pad := width - lipgloss.Width(res); pad > 0 {
		res += strings.Repeat(" ", pad)
	}
	return res
}

func formatAge(updated, now int64) string {
	if updated <= 0 {
		return ""
	}
	d := now - updated
	if d < 0 {
		d = 0
	}
	switch {
	case d < 60:
		return fmt.Sprintf("%ds", d)
	case d < 3600:
		return fmt.Sprintf("%dm", d/60)
	case d < 86400:
		return fmt.Sprintf("%dh", d/3600)
	default:
		return fmt.Sprintf("%dd", d/86400)
	}
}

func (m model) groupSummary(r row) string {
	counts := map[string]int{}
	for _, s := range m.sessions {
		if s.Project() == r.project {
			counts[s.State]++
		}
	}
	var parts []string
	for _, st := range []string{"blocked", "failed", "working", "idle"} {
		if counts[st] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[st], st))
		}
	}
	return strings.Join(parts, " · ")
}

// jump brings the terminal the session runs in to the front. tmux first so the
// right pane is selected, then iTerm2, Ghostty or VS Code so the right window is on top.
// Returns "" on success, otherwise what went wrong.
func jump(s Session) string {
	// The live pid gives the tty as it is now. That beats one a hook saw hours
	// ago, and covers sessions that had no event since wmw learned about Ghostty.
	// The TERM_PROGRAM check keeps a jump from launching Ghostty for iTerm2 users.
	if s.PID != 0 && s.Pane == "" && s.ITerm == "" && s.Term == "" &&
		(s.Ghostty != "" || os.Getenv("TERM_PROGRAM") == "ghostty") {
		if t := ttyOf(s.PID); t != "" {
			s.Ghostty = t
		}
	}
	if s.Pane == "" && s.ITerm == "" && s.Ghostty == "" && s.Term == "" {
		return s.Project() + " was not started in tmux, iTerm2, Ghostty, or VS Code"
	}
	var problems []string
	if s.Pane != "" && os.Getenv("TMUX") != "" {
		exec.Command("tmux", "select-pane", "-t", s.Pane).Run()
		exec.Command("tmux", "select-window", "-t", s.Pane).Run()
		if exec.Command("tmux", "switch-client", "-t", s.Pane).Run() != nil {
			problems = append(problems, "tmux pane gone")
		}
	}
	if s.ITerm != "" {
		cmd := exec.Command("osascript", "-", s.ITerm)
		cmd.Stdin = strings.NewReader(iTermFocus)
		if res, err := cmd.Output(); err != nil || strings.TrimSpace(string(res)) != "ok" {
			problems = append(problems, "iTerm2 session gone")
		}
	}
	if s.Ghostty != "" {
		cmd := exec.Command("osascript", "-", s.Ghostty, selfGhosttyTTY())
		cmd.Stdin = strings.NewReader(ghosttyFocus)
		if res, err := cmd.Output(); err != nil || strings.TrimSpace(string(res)) != "ok" {
			problems = append(problems, "Ghostty terminal gone")
		}
	}
	if s.Term == "vscode" {
		// -r reuses the window that has the repo open, which is what raises it.
		// The git root matters: pointing -r at a subfolder would add it to the workspace.
		root := s.CWD
		if b, err := exec.Command("git", "-C", s.CWD, "rev-parse", "--show-toplevel").Output(); err == nil {
			root = strings.TrimSpace(string(b))
		}
		if exec.Command("code", "-r", root).Run() != nil {
			problems = append(problems, "code CLI failed")
		}
	}
	if len(problems) == 0 {
		return ""
	}
	return s.Project() + ": " + strings.Join(problems, ", ")
}

// selfGhosttyTTY returns the Ghostty tty running wmw itself, used so jumping
// from Ghostty's Quick Terminal to a regular window can dismiss the panel.
func selfGhosttyTTY() string {
	if os.Getenv("TMUX") != "" {
		if out, err := exec.Command("tmux", "display-message", "-p", "#{client_tty}").Output(); err == nil {
			if t := strings.TrimSpace(string(out)); strings.HasPrefix(t, "/dev/") {
				return t
			}
		}
	}
	return ttyOf(os.Getpid())
}

const ghosttyFocus = `on run argv
  set targetTTY to item 1 of argv
  set selfTTY to ""
  if (count of argv) >= 2 then set selfTTY to item 2 of argv
  tell application "Ghostty"
    set targetTerm to missing value
    set targetTab to missing value
    set targetWin to missing value
    set selfInWindow to false
    repeat with w in windows
      repeat with tb in tabs of w
        repeat with t in terminals of tb
          set curTTY to tty of t
          if curTTY is targetTTY then
            set targetTerm to t
            set targetTab to tb
            set targetWin to w
          end if
          if selfTTY is not "" and curTTY is selfTTY then
            set selfInWindow to true
          end if
        end repeat
      end repeat
    end repeat
    if targetTerm is not missing value then
      set closedQuick to false
      if selfTTY is not "" and not selfInWindow then
        repeat with t in terminals
          if tty of t is selfTTY then
            perform action "toggle_quick_terminal" on t
            set closedQuick to true
            exit repeat
          end if
        end repeat
      end if
      select tab targetTab
      activate window targetWin
      focus targetTerm
      activate
      if closedQuick then
        delay 0.25
        select tab targetTab
        activate window targetWin
        focus targetTerm
        activate
      end if
      return "ok"
    end if
    repeat with t in terminals
      if tty of t is targetTTY then
        focus t
        activate
        return "ok"
      end if
    end repeat
  end tell
  return "gone"
end run
`

const iTermFocus = `on run argv
  tell application "iTerm2"
    repeat with w in windows
      repeat with t in tabs of w
        repeat with s in sessions of t
          if id of s is item 1 of argv then
            select s
            select t
            select w
            activate
            return "ok"
          end if
        end repeat
      end repeat
    end repeat
  end tell
  return "gone"
end run
`

var (
	pidAliveFn    = pidAlive
	procCommFn    = procComm
	stopProcessFn = stopProcess
	stopGrace     = 2 * time.Second
	stopPoll      = 100 * time.Millisecond
)

var protectedProcs = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true,
	"tmux": true, "screen": true, "login": true, "launchd": true,
	"iterm2": true, "ghostty": true, "terminal": true,
	"wezterm-gui": true, "alacritty": true, "kitty": true,
	"code": true, "electron": true,
}

func procComm(pid int) string {
	if pid <= 0 {
		return ""
	}
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return ""
	}
	return filepath.Base(strings.TrimPrefix(line, "-"))
}

func isProtectedProc(pid int, comm string) bool {
	if pid <= 1 || pid == os.Getpid() || pid == os.Getppid() {
		return true
	}
	return protectedProcs[strings.ToLower(comm)]
}

// prepareRename enters inline rename mode for the selected session.
func (m model) prepareRename() (tea.Model, tea.Cmd) {
	rs := m.rows()
	if len(rs) == 0 || m.cursor >= len(rs) {
		return m, nil
	}
	r := rs[m.cursor]
	m.sel = r.key
	if r.n > 1 {
		if m.open[r.project] {
			m.msg = "select a session to rename"
		} else {
			m.msg = "expand group to rename a session"
		}
		m.msgErr = false
		return m, nil
	}
	runes := []rune(r.s.Title)
	m.rename = &renamePrompt{
		sid:     r.s.SID,
		project: r.project,
		runes:   runes,
		pos:     len(runes),
	}
	return m, nil
}

// prepareStop builds a confirmation prompt for stopping the selected session
// or all sessions in a selected project group.
func (m model) prepareStop() (tea.Model, tea.Cmd) {
	rs := m.rows()
	if len(rs) == 0 || m.cursor >= len(rs) {
		return m, nil
	}
	r := rs[m.cursor]
	m.sel = r.key

	var targets []Session
	if r.n > 1 {
		for _, s := range m.sessions {
			if s.Project() == r.project {
				targets = append(targets, s)
			}
		}
	} else {
		targets = []Session{r.s}
	}

	targetSIDs := map[string]bool{}
	for _, s := range targets {
		targetSIDs[s.SID] = true
	}

	seenPID := map[int]bool{}
	var (
		liveTargets []Session
		deadTargets []Session
		pids        []int
		comms       []string
		noPID       int
		blockedMsg  string
	)
	for _, s := range targets {
		if s.PID == 0 {
			noPID++
			continue
		}
		if !pidAliveFn(s.PID) {
			deadTargets = append(deadTargets, s)
			continue
		}
		comm := procCommFn(s.PID)
		if isProtectedProc(s.PID, comm) {
			if blockedMsg == "" {
				name := comm
				if name == "" {
					name = "protected process"
				}
				blockedMsg = fmt.Sprintf("refusing to stop %s (pid %d)", name, s.PID)
			}
			continue
		}
		liveTargets = append(liveTargets, s)
		if !seenPID[s.PID] {
			seenPID[s.PID] = true
			pids = append(pids, s.PID)
			comms = append(comms, comm)
		}
	}

	if len(pids) == 0 {
		if blockedMsg != "" {
			m.msg, m.msgErr = blockedMsg, true
			return m, nil
		}
		if len(deadTargets) > 0 && noPID == 0 {
			now := time.Now().Unix()
			for _, s := range deadTargets {
				appendEvent(Event{TS: now, Ev: "SessionEnd", SID: s.SID})
			}
			m.msg, m.msgErr = r.project+": already stopped", false
			return m, reload
		}
		m.msg, m.msgErr = r.project+": no PID known for session", true
		return m, nil
	}

	shared := 0
	for _, s := range m.sessions {
		if !targetSIDs[s.SID] && seenPID[s.PID] {
			shared++
		}
	}

	m.confirm = &stopConfirm{
		project:  r.project,
		isGroup:  r.n > 1,
		sessions: append(liveTargets, deadTargets...),
		pids:     pids,
		comms:    comms,
		shared:   shared,
		noPID:    noPID,
	}
	return m, nil
}

func stopCmd(c stopConfirm) tea.Cmd {
	return func() tea.Msg {
		pidErr := map[int]error{}
		var problems []string
		for _, pid := range c.pids {
			if err := stopProcessFn(pid); err != nil {
				pidErr[pid] = err
				problems = append(problems, fmt.Sprintf("pid %d: %v", pid, err))
			}
		}
		now := time.Now().Unix()
		stopped := 0
		for _, s := range c.sessions {
			if pidErr[s.PID] == nil {
				appendEvent(Event{TS: now, Ev: "SessionEnd", SID: s.SID})
				stopped++
			}
		}
		if len(problems) > 0 {
			return stopMsg{text: c.project + ": " + strings.Join(problems, "; "), err: true}
		}
		if c.isGroup {
			return stopMsg{text: fmt.Sprintf("stopped %d sessions in %s", stopped, c.project)}
		}
		return stopMsg{text: "stopped " + c.project}
	}
}

// stopProcess sends SIGTERM, waits up to stopGrace for a clean exit, and
// escalates to SIGKILL if the process does not exit.
func stopProcess(pid int) error {
	if !pidAliveFn(pid) {
		return nil
	}
	if comm := procCommFn(pid); isProtectedProc(pid, comm) {
		if comm == "" {
			comm = "protected process"
		}
		return fmt.Errorf("refusing to stop %s (pid %d)", comm, pid)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(stopGrace)
	for time.Now().Before(deadline) {
		if !pidAliveFn(pid) {
			return nil
		}
		time.Sleep(stopPoll)
	}
	if !pidAliveFn(pid) {
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	killDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(killDeadline) {
		if !pidAliveFn(pid) {
			return nil
		}
		time.Sleep(stopPoll)
	}
	if pidAliveFn(pid) {
		return fmt.Errorf("pid %d did not exit", pid)
	}
	return nil
}
