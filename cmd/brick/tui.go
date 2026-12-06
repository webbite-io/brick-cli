package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// logRingCap is the number of most-recent log lines kept in memory for the
// sync TUI's scrollback and search — deep enough to search back through a
// good chunk of history, capped so memory use stays bounded on a
// long-running sync.
const logRingCap = 1000

// logRing is a fixed-capacity circular buffer of log lines; once full, the
// oldest line is evicted to make room for each new one.
type logRing struct {
	lines [logRingCap]string
	start int
	count int
}

func (r *logRing) push(line string) {
	r.pushReturningIndex(line)
}

// pushReturningIndex pushes line exactly like push, and additionally returns
// the raw slot it landed in — for a caller (spinnerLineMsg handling) that
// needs to keep updating that exact line later via setAt, regardless of how
// many unrelated lines get pushed in between. Tracking a raw index rather
// than assuming "the last line is still mine" matters because other log
// lines can land concurrently — e.g. the agent connection's own log.Printf
// races the bootstrap spinner in practice — and "last line" would then be
// wrong the moment one of those interleaves.
func (r *logRing) pushReturningIndex(line string) int {
	idx := (r.start + r.count) % logRingCap
	r.lines[idx] = line
	if r.count < logRingCap {
		r.count++
	} else {
		r.start = (r.start + 1) % logRingCap
	}
	return idx
}

// setAt overwrites the raw slot idx (as returned by pushReturningIndex) in
// place, without disturbing any other line.
func (r *logRing) setAt(idx int, line string) {
	r.lines[idx] = line
}

// all returns every buffered line, oldest first.
func (r *logRing) all() []string {
	out := make([]string, r.count)
	for i := 0; i < r.count; i++ {
		out[i] = r.lines[(r.start+i)%logRingCap]
	}
	return out
}

// logLineMsg carries one already-formatted log line (as produced by the
// standard log package, see tuiLogWriter) into the TUI's Update loop.
type logLineMsg string

// spinnerLineMsg carries one frame (done == false) or the finished result
// (done == true) of an in-progress spinner — see runWithSpinnerTUI — sent
// directly to the program rather than through the log package, so unlike an
// ordinary logLineMsg it is never mirrored into brick.log. Each frame
// replaces the previous one in the log pane in place (tracked by ring index —
// see syncTUIModel.spinnerRingIdx), mimicking a real terminal spinner instead
// of pushing a new scrollback line on every tick.
type spinnerLineMsg struct {
	text string
	done bool
}

// quotaMsg carries a refreshed storage quota into the TUI's Update loop; see
// syncEngine.onQuota.
type quotaMsg struct{ q *storageQuota }

// tuiLogWriter is an io.Writer that forwards each line written to it into a
// running sync TUI program, splitting on '\n' the same way liveWindow used
// to. Installed via log.SetOutput so every existing log.Printf call site
// across the binary keeps working unchanged.
//
// Write must never block the calling goroutine on delivering to the TUI:
// log.Printf can be called synchronously from the TUI's own Update goroutine
// (e.g. pressing 'p' runs togglePause -> setPaused -> log.Printf on that
// same goroutine), and prog.Send blocks until the eventLoop goroutine
// receives it — a direct, synchronous Send from Write in that situation
// would have the goroutine send to itself and deadlock the whole program.
// Write instead only enqueues onto a buffered channel, and a separate
// goroutine (started by newTUILogWriter) drains it and calls prog.Send.
type tuiLogWriter struct {
	prog  *tea.Program
	lines chan string
}

// tuiLogQueueCap bounds how many not-yet-delivered log lines tuiLogWriter
// buffers before dropping the oldest to make room for new ones. Sized well
// above logRingCap so an ordinary burst of activity never drops anything the
// user would notice; a drop only skips a line in the on-screen TUI — the
// brick.log mirror written alongside it via io.MultiWriter is unaffected.
const tuiLogQueueCap = 4096

// newTUILogWriter creates a tuiLogWriter and starts its forwarding
// goroutine.
func newTUILogWriter(prog *tea.Program) *tuiLogWriter {
	w := &tuiLogWriter{prog: prog, lines: make(chan string, tuiLogQueueCap)}
	go w.forward()
	return w
}

// forward drains queued lines and sends them to the program one at a time,
// on a goroutine of its own so Write is never the one blocked on prog.Send.
func (w *tuiLogWriter) forward() {
	for line := range w.lines {
		w.prog.Send(logLineMsg(line))
	}
}

// Write queues each line for the TUI, in the form it shows (see
// tuiLogLine), leaving out those logged with logFileOnly.
func (w *tuiLogWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if line, ok := tuiLogLine(line); ok {
			w.enqueue(line)
		}
	}
	return len(p), nil
}

// show puts line in the TUI only, timestamped like a log line — for the
// connectivity notices (see connectivity.setDisplay).
func (w *tuiLogWriter) show(line string) {
	w.enqueue(logLinePrefix() + line)
}

func (w *tuiLogWriter) enqueue(line string) {
	select {
	case w.lines <- line:
	default:
		// Queue is full — drop the oldest buffered line to make room
		// rather than blocking the caller.
		select {
		case <-w.lines:
		default:
		}
		select {
		case w.lines <- line:
		default:
		}
	}
}

// searchHitStyle highlights a matched substring the way search hits are
// commonly shown in terminal UIs (reverse video), rather than relying on a
// specific foreground colour that might clash with a user's theme.
var searchHitStyle = lipgloss.NewStyle().Reverse(true).Bold(true)

// syncTUIModel is the Bubble Tea model behind the full-screen interactive
// sync view: a fixed top row (name/version, sync folder), a scrolling log
// pane in between fed by logLineMsg, and two fixed bottom rows (commands,
// storage), all separated by full-width dividers. It replaces the old
// liveWindow cursor-up repaint trick with a real alt-screen program, which
// also gets correct resize handling (tea.WindowSizeMsg) for free.
type syncTUIModel struct {
	version, folder string

	width, height int

	ring      logRing
	viewport  viewport.Model
	following bool // true = auto-scroll to the newest line as it arrives

	// spinnerActive is true while a spinner (see spinnerLineMsg) is running;
	// spinnerRingIdx is the exact ring slot (from logRing.pushReturningIndex)
	// its next frame updates in place via logRing.setAt. Tracked by index
	// rather than "the ring's last line", because other lines routinely land
	// concurrently — e.g. the agent connection's own log.Printf races the
	// bootstrap spinner in practice — and "last line" would then either
	// clobber that unrelated line or, worse, make the spinner think it needs
	// to start a whole new line of its own, duplicating itself on screen
	// every time something else logs mid-spin.
	spinnerActive  bool
	spinnerRingIdx int

	quota  *storageQuota
	paused bool

	// remoteControl is set (see setRemoteControl) when remote control is on
	// for this run; rcAccess is "R/O" or "R/W" when exactly one root is
	// exposed, and empty otherwise. Both are shown in topRow.
	remoteControl bool
	rcAccess      string

	// toggleRCAccess, when set (see setRCAccessToggle), is what the R
	// shortcut runs to flip the one root between R/O and R/W; nil means
	// there's no single root to toggle, and the shortcut isn't offered.
	toggleRCAccess func() (readOnly bool, err error)

	// checkVersion, when set (see setUpdateCheck), is polled every
	// updateCheckInterval for the latest released version; once that differs
	// from version, updateAvailable is set and topRow shows a restart notice.
	checkVersion    func() (string, error)
	updateAvailable bool

	// rcOnly is set for `brick rc`, which runs no sync: the Detach and
	// Pause shortcuts are neither offered nor handled.
	rcOnly bool

	searching  bool // the search input row is visible/focused
	search     textinput.Model
	matchCount int
	totalCount int

	// Outward signals — same contract the old readSyncKeys goroutine used,
	// so nothing downstream of runSyncLoop needs to change.
	cancel          context.CancelFunc
	detachRequested *atomic.Bool
	togglePause     func()
}

func newSyncTUIModel(version, folder string, cancel context.CancelFunc, detachRequested *atomic.Bool, togglePause func()) *syncTUIModel {
	search := textinput.New()
	search.Prompt = "/"
	search.CharLimit = 200

	return &syncTUIModel{
		version:         version,
		folder:          folder,
		following:       true,
		viewport:        viewport.New(0, 0),
		search:          search,
		cancel:          cancel,
		detachRequested: detachRequested,
		togglePause:     togglePause,
	}
}

// newRCTUIModel is the TUI for `brick rc`: the same log view, with
// rcFolderLabel where the sync folder would go and only Ctrl+C, search and
// (with a single root) Toggle R/W as commands.
func newRCTUIModel(version string, cancel context.CancelFunc) *syncTUIModel {
	m := newSyncTUIModel(version, rcFolderLabel, cancel, &atomic.Bool{}, func() {})
	m.rcOnly = true
	return m
}

// setRemoteControl marks remote control as on in topRow, along with the
// access level of roots when there's exactly one of them.
func (m *syncTUIModel) setRemoteControl(roots []agentRoot) {
	m.remoteControl = true
	m.rcAccess = ""
	if len(roots) == 1 {
		m.rcAccess = "R/W"
		if roots[0].readOnly {
			m.rcAccess = "R/O"
		}
	}
}

// setRCAccessToggle enables the R shortcut with toggle, as built by
// rcAccessToggle. A nil toggle leaves it off.
func (m *syncTUIModel) setRCAccessToggle(toggle func() (bool, error)) {
	if m.rcAccess != "" {
		m.toggleRCAccess = toggle
	}
}

// rcAccessMsg carries the outcome of a Toggle R/W press back to Update:
// the root's readOnly afterwards, or the error (already logged) that kept it
// from changing.
type rcAccessMsg struct {
	readOnly bool
	err      error
}

// updateCheckInterval is how often a running TUI looks for a new release.
const updateCheckInterval = 30 * time.Minute

// updateCheckTickMsg says it's time to look for a new release;
// updateCheckMsg carries what that found, or the error that kept it from
// finding out.
type updateCheckTickMsg struct{}

type updateCheckMsg struct {
	version string
	err     error
}

// setUpdateCheck makes the TUI poll check (getRemoteVersion in production)
// for a new release every updateCheckInterval. The first poll comes one
// interval in, as startup has already run checkForUpdates.
func (m *syncTUIModel) setUpdateCheck(check func() (string, error)) {
	m.checkVersion = check
}

func scheduleUpdateCheck() tea.Cmd {
	return tea.Tick(updateCheckInterval, func(time.Time) tea.Msg { return updateCheckTickMsg{} })
}

func (m *syncTUIModel) Init() tea.Cmd {
	if m.checkVersion == nil {
		return nil
	}
	return scheduleUpdateCheck()
}

func (m *syncTUIModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
		m.refreshContent()
		return m, nil

	case logLineMsg:
		m.ring.push(string(msg))
		m.refreshContent()
		return m, nil

	case spinnerLineMsg:
		if m.spinnerActive {
			m.ring.setAt(m.spinnerRingIdx, msg.text)
		} else {
			m.spinnerRingIdx = m.ring.pushReturningIndex(msg.text)
			m.spinnerActive = true
		}
		if msg.done {
			m.spinnerActive = false
		}
		m.refreshContent()
		return m, nil

	case quotaMsg:
		m.quota = msg.q
		return m, nil

	case updateCheckTickMsg:
		check := m.checkVersion
		if check == nil {
			return m, nil
		}
		return m, func() tea.Msg {
			v, err := check()
			return updateCheckMsg{version: v, err: err}
		}

	case updateCheckMsg:
		// Same test as checkForUpdates: any release other than this one.
		if msg.err == nil && msg.version != "" && msg.version != m.version {
			m.updateAvailable = true
			return m, nil // nothing more to learn until the restart
		}
		return m, scheduleUpdateCheck()

	case rcAccessMsg:
		if msg.err != nil {
			return m, nil
		}
		m.rcAccess = "R/W"
		if msg.readOnly {
			m.rcAccess = "R/O"
		}
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m *syncTUIModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.searching {
		switch msg.String() {
		case "ctrl+c":
			m.cancel()
			return m, tea.Quit
		case "esc":
			m.searching = false
			m.search.Blur()
			m.search.SetValue("")
			m.following = true
			m.layout()
			m.refreshContent()
			return m, nil
		case "enter":
			// Leave search mode but keep the filtered results on screen,
			// frozen (not following), so they can be read/scrolled; '/'
			// re-opens the box to keep refining the same query.
			m.searching = false
			m.search.Blur()
			m.following = false
			m.layout()
			m.refreshContent()
			return m, nil
		}
		var cmd tea.Cmd
		m.search, cmd = m.search.Update(msg)
		m.refreshContent()
		return m, cmd
	}

	switch msg.String() {
	case "ctrl+c":
		m.cancel()
		return m, tea.Quit
	case "d", "D":
		if daemonSupported && !m.rcOnly {
			m.detachRequested.Store(true)
			m.cancel()
			return m, tea.Quit
		}
	case "p", "P":
		if m.rcOnly {
			return m, nil
		}
		m.togglePause()
		m.paused = !m.paused
		return m, nil
	case "r", "R":
		if m.toggleRCAccess == nil {
			return m, nil
		}
		// Run off the update loop: saving the config waits on tokenMu,
		// which a token refresh holds across its network round trip.
		toggle := m.toggleRCAccess
		return m, func() tea.Msg {
			readOnly, err := toggle()
			if err != nil {
				log.Printf("Could not change remote control access: %v", err)
			} else {
				level := "read/write"
				if readOnly {
					level = "read-only"
				}
				log.Printf("Remote control access changed to %s", level)
			}
			return rcAccessMsg{readOnly: readOnly, err: err}
		}
	case "/":
		m.searching = true
		m.following = true
		m.layout()
		m.refreshContent()
		return m, m.search.Focus()
	case "home":
		m.viewport.GotoTop()
		m.following = false
		return m, nil
	case "end":
		m.viewport.GotoBottom()
		m.following = true
		return m, nil
	}

	var cmd tea.Cmd
	m.viewport, cmd = m.viewport.Update(msg)
	m.following = m.viewport.AtBottom()
	return m, cmd
}

// layout recomputes the viewport's dimensions from the terminal size and
// whether the search row is currently shown, so it always fills exactly the
// space left over by the fixed top row, dividers, search row and bottom two
// rows — called on every resize and whenever search is toggled.
func (m *syncTUIModel) layout() {
	fixed := 5 // top row + divider + divider + commands + storage
	if m.searching {
		fixed++ // search input row
	}
	h := m.height - fixed
	if h < 0 {
		h = 0
	}
	w := m.width
	if w < 0 {
		w = 0
	}
	m.viewport.Width = w
	m.viewport.Height = h

	// Reserve room after the input for the " N/M matches" counter appended
	// in searchRow — textinput.Width pads the value out to that many
	// columns, so without this reservation the counter gets pushed past the
	// terminal's right edge and truncated away.
	inputWidth := w - lipgloss.Width(m.search.Prompt) - searchCounterBudget
	if inputWidth < 1 {
		inputWidth = 1
	}
	m.search.Width = inputWidth
}

// searchCounterBudget is the columns reserved for searchRow's trailing
// " N/M matches" text — comfortably covers counts up to the 4-digit ring
// buffer capacity (" 1000/1000 matches" is 19 columns).
const searchCounterBudget = 20

// refreshContent rebuilds the viewport's content from the ring buffer,
// applying the active search filter (if any) and padding short content with
// leading blank lines so the log grows from the bottom of the pane upward
// rather than sitting pinned to the top.
func (m *syncTUIModel) refreshContent() {
	lines := m.ring.all()
	m.totalCount = len(lines)

	if query := m.search.Value(); query != "" {
		lines, m.matchCount = filterLines(lines, query)
	} else {
		m.matchCount = len(lines)
	}

	if pad := m.viewport.Height - len(lines); pad > 0 {
		lines = append(make([]string, pad), lines...)
	}
	m.viewport.SetContent(strings.Join(lines, "\n"))
	if m.following {
		m.viewport.GotoBottom()
	}
}

// filterLines returns the lines matching query (case-insensitive substring,
// with the matched span highlighted), hiding the rest — similar to how fzf
// hides non-matching entries — and the number of matches.
func filterLines(lines []string, query string) (out []string, matched int) {
	q := strings.ToLower(query)
	out = make([]string, 0, len(lines))
	for _, line := range lines {
		if !strings.Contains(strings.ToLower(line), q) {
			continue
		}
		out = append(out, highlightMatches(line, query))
		matched++
	}
	return out, matched
}

// highlightMatches wraps every case-insensitive occurrence of query in line
// with searchHitStyle.
func highlightMatches(line, query string) string {
	lower, q := strings.ToLower(line), strings.ToLower(query)
	var b strings.Builder
	i := 0
	for {
		rel := strings.Index(lower[i:], q)
		if rel < 0 {
			b.WriteString(line[i:])
			return b.String()
		}
		start := i + rel
		end := start + len(q)
		b.WriteString(line[i:start])
		b.WriteString(searchHitStyle.Render(line[start:end]))
		i = end
	}
}

func (m *syncTUIModel) View() string {
	if m.width <= 0 || m.height <= 0 {
		return ""
	}
	divider := strings.Repeat("─", m.width)

	var b strings.Builder
	b.WriteString(m.topRow())
	b.WriteByte('\n')
	b.WriteString(divider)
	b.WriteByte('\n')
	b.WriteString(m.viewport.View())
	b.WriteByte('\n')
	if m.searching {
		b.WriteString(m.searchRow())
		b.WriteByte('\n')
	}
	b.WriteString(divider)
	b.WriteByte('\n')
	b.WriteString(m.commandsLine())
	b.WriteByte('\n')
	b.WriteString(m.footerStorageLine())
	return b.String()
}

// topRow renders "Webbite Brick CLI vX.Y.Z" on the left, followed by the
// remote control, paused and new version notices when they apply, and the
// synced folder on the right, ellipsizing the folder from the left (keeping
// its more identifying tail) if the two don't both fit. The new version
// notice comes last on the left and is itself cut short when the row is too
// narrow for it.
func (m *syncTUIModel) topRow() string {
	title := "Webbite Brick CLI"
	left := fmt.Sprintf("%s v%s", title, m.version)
	if m.remoteControl {
		left += remoteControlNoticePlain
		if m.rcAccess != "" {
			left += " (" + m.rcAccess + ")"
		}
	}
	if m.paused {
		left += pausedNoticePlain
	}
	update := ""
	if m.updateAvailable {
		update = ellipsizeRight(updateNoticePlain, m.width-lipgloss.Width(left)-lipgloss.Width(noticeSeparator))
	}
	if update != "" {
		left += noticeSeparator + update
	}
	budget := m.width - lipgloss.Width(left) - 1
	if budget < 0 {
		budget = 0
	}
	right := ellipsizeLeft(m.folder, budget)
	gap := m.width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 0 {
		gap = 0
	}
	styledLeft := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("226")).Render(title) +
		lipgloss.NewStyle().Bold(true).Render(fmt.Sprintf(" v%s", m.version))
	if m.remoteControl {
		styledLeft += " · " + lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39")).Render("⚡ Remote Control On")
		if m.rcAccess != "" {
			accessColor := lipgloss.Color("196") // red: read-only
			if m.rcAccess == "R/W" {
				accessColor = lipgloss.Color("120") // green: read/write
			}
			styledLeft += " " + lipgloss.NewStyle().Bold(true).Foreground(accessColor).Render("("+m.rcAccess+")")
		}
	}
	if m.paused {
		styledLeft += " · " + lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("208")).Render("⚠️ Syncing is paused")
	}
	if update != "" {
		styledLeft += noticeSeparator + lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196")).Render(update)
	}
	return styledLeft + strings.Repeat(" ", gap) + right
}

// noticeSeparator goes between the notices on topRow's left side.
const noticeSeparator = " · "

// updateNoticePlain is the new version notice, before topRow colours it red.
const updateNoticePlain = "🔥 New version available - restart!"

// ellipsizeRight clips s to width columns, keeping its start and ending it
// with an ellipsis when it's too wide.
func ellipsizeRight(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= width {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r))+1 > width {
		r = r[:len(r)-1]
	}
	return strings.TrimRight(string(r), " ") + "…"
}

// pausedNoticePlain is the unstyled form of the paused notice appended to
// topRow's left side, used only to measure its width (via lipgloss.Width)
// when computing layout — must be kept in sync with the styled text built in
// topRow.
const pausedNoticePlain = " · ⚠️ Syncing is paused"

// remoteControlNoticePlain is the unstyled form of the remote control notice
// (without its access level), used the same way as pausedNoticePlain.
const remoteControlNoticePlain = " · ⚡ Remote Control On"

// ellipsizeLeft clips s to width columns, prefixing an ellipsis and keeping
// the tail when it's too wide — for a path, the end is more identifying
// than the start.
func ellipsizeLeft(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= width {
		return s
	}
	if width == 1 {
		return "…"
	}
	r := []rune(s)
	keep := width - 1
	if keep > len(r) {
		keep = len(r)
	}
	return "…" + string(r[len(r)-keep:])
}

func (m *syncTUIModel) searchRow() string {
	counts := fmt.Sprintf(" %d/%d matches", m.matchCount, m.totalCount)
	return m.search.View() + counts
}

func (m *syncTUIModel) commandsLine() string {
	colored := ansiLightGreen + "Ctrl+C" + ansiReset + ": Stop"
	if m.rcOnly {
		if m.toggleRCAccess != nil {
			colored += " • " + ansiLightGreen + "R" + ansiReset + ": Toggle R/W"
		}
		colored += " • " + ansiLightGreen + "/" + ansiReset + ": Search"
		return fmt.Sprintf("%sCommands:%s %s", ansiPurple, ansiReset, colored)
	}
	if daemonSupported {
		colored += " • " + ansiLightGreen + "D" + ansiReset + ": Detach as daemon"
	}
	pauseLabel := "Pause sync"
	if m.paused {
		pauseLabel = "Resume sync"
	}
	colored += " • " + ansiLightGreen + "P" + ansiReset + ": " + pauseLabel
	if m.toggleRCAccess != nil {
		colored += " • " + ansiLightGreen + "R" + ansiReset + ": Toggle R/W"
	}
	colored += " • " + ansiLightGreen + "/" + ansiReset + ": Search"
	return fmt.Sprintf("%sCommands:%s %s", ansiPurple, ansiReset, colored)
}

func (m *syncTUIModel) footerStorageLine() string {
	return quotaLine(m.quota)
}
