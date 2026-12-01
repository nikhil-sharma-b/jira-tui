// Package ui is the bubbletea layer. It depends on jira.Client and nothing
// else from that package, so UI tests substitute a fake client.
//
// Every Jira call is an asynchronous tea.Cmd; the loop never blocks. Cached
// data renders stale-while-revalidate (show cache immediately, replace
// silently when the response lands); uncached data shows a spinner in the
// affected pane only, leaving the rest interactive.
package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/nikhil-sharma-b/jira-tui/internal/cache"
	"github.com/nikhil-sharma-b/jira-tui/internal/config"
	"github.com/nikhil-sharma-b/jira-tui/internal/jira"
)

// Mode is the vim modal state. Esc returns to ModeNormal from anywhere; no
// widget may consume it.
type Mode int

const (
	ModeNormal Mode = iota
	ModeCommand
	ModeSearch
	ModePicker
)

// Pane identifies a focus target. Panes are addressed directly by chord, never
// cycled -- Tab-cycling is the specific friction this tool exists to remove.
type Pane int

const (
	PaneList Pane = iota
	PaneDetail
)

// Section is a region within the detail pane. Comments and attachments live
// inside detail rather than as sibling panes: three panes is unreadable at 80
// columns in a tmux split.
type Section int

const (
	SectionDescription Section = iota
	SectionComments
	SectionAttachments
)

// Options wires a Model. Pin is the work item this session is bound to, empty
// when unpinned.
type Options struct {
	Client jira.Client
	Cache  *cache.Cache
	Config *config.Config
	Pin    string
	// Copy writes text to the system clipboard. It defaults to an OSC 52
	// sequence, which works through tmux when set-clipboard is enabled.
	Copy func(string) error
	// OpenURL hands a URL to the platform browser.
	OpenURL func(string) error
	// OpenFile hands a downloaded attachment to the system opener.
	OpenFile func(string) error
	// DownloadDir is where attachments are downloaded to before being opened.
	// It defaults to a directory under the system temporary directory.
	DownloadDir string
	// EditorExec defaults to tea.ExecProcess, which releases and restores the
	// terminal around the configured editor.
	EditorExec EditorExec
	// ShellExec runs a :! command the way EditorExec runs the editor. The
	// default also copies what the command writes to the terminal, so it is
	// seen as it runs as well as collected for the pager.
	ShellExec EditorExec
	// SearchDebounce is how long a keystroke in a picker that searches the
	// server waits for the next one. Zero takes defaultSearchDebounce; a test
	// sets it short so that what is being asserted is the ordering rather than
	// the wait.
	SearchDebounce time.Duration
	// Terminal is what the terminal can draw images with, which Run finds
	// out before the UI starts. The zero value is a terminal that draws
	// half-blocks only.
	Terminal Terminal
	// WriteGraphics sends a graphics command to the terminal outside the
	// frame. It defaults to discarding it, which only a terminal that
	// Terminal says has graphics would notice.
	WriteGraphics func(seq string)
	// CellSize is a cell's size in pixels, zero when unknown. It defaults to
	// asking the terminal.
	CellSize func() (width, height int)
}

// Model is the root bubbletea model. It owns the query, the loaded result set
// and the failure of the last request; everything a keypress means arrives
// from the dispatcher as a named action, so no key is bound here.
type Model struct {
	client jira.Client
	cfg    *config.Config
	store  store

	bindings *config.Bindings
	dispatch *Dispatcher
	help     *Help

	// query is the JQL currently on screen.
	query string
	// columns is nil until the site's field metadata has resolved the
	// configured column names, which is also when the first search can be
	// built -- there is nothing to ask for before then.
	columns []Column

	list   list
	detail detailPane
	focus  Pane

	// view is how the work items pane draws the list: config.ViewList or
	// config.ViewBoard. board is where the board is scrolled to, kept while
	// the list is up so that switching back finds it where it was left.
	view  string
	board board
	// rankField is the site's Rank field, which orders the cards in a lane the
	// way Jira's own board orders them. Empty when the site has none.
	rankField string
	// layout is the Jira board the board view follows, nil when there is none
	// to follow. layoutFor is what it was looked up for, which is what a
	// response that outlived its question is recognised by.
	layout    *jira.Board
	layoutFor boardTarget

	listVisible   bool
	detailVisible bool
	zoomed        bool
	pin           string
	jumps         jumplist
	// queryBack holds the queries <leader>/ replaced, most recent last.
	queryBack []string

	// prompt is the commandline or the search line while one is open, nil in
	// normal mode. It is paired with the dispatcher's modal state, which is
	// what routes keys to it; openPrompt and closePrompt are the only two
	// places that pairing is made or broken, so it has somewhere to be got
	// right rather than being everyone's business.
	prompt *prompt
	// history is the commandline's, for this session. Search keeps none: the
	// ticket asks for a command history, and a second one is a second thing
	// to explain for a line that is usually retyped in full anyway.
	history history
	// search is the in-pane search: what is being looked for in the rows that
	// are loaded.
	search paneSearch
	// filter is the :filter pattern, empty when every loaded row is shown.
	filter string

	// picker is the choice on screen while one is being made, nil otherwise.
	// Like prompt it is paired with the dispatcher's modal state, and
	// beginTransitionPicker and closePicker are the only two places that
	// pairing is made or broken.
	picker *picker
	// transitionRequest orders every transition fetch and write, so a response
	// that outlived its question -- the picker closed, the focus moved, another
	// transition started -- is recognised and dropped.
	transitionRequest uint64
	// transitionNames are the live names a single completion keystroke is
	// completing over. They are set when the fetch lands and cleared in the
	// same call: transitions are never cached, and a completion offering a name
	// from a minute ago would be the same lie a cache would tell.
	transitionNames []string

	// assignRequest orders every user search and every assignment, so a
	// response that outlived its question -- the picker closed, another letter
	// typed, an assignment already started -- is recognised and dropped. It is
	// what makes the search debounced rather than merely delayed.
	assignRequest uint64
	// searchDebounce is how long a keystroke waits for the next one before the
	// server is asked about it.
	searchDebounce time.Duration
	// myself is the authenticated account, fetched once on the first assignment
	// of a session and kept: who the user is does not change while jt is open,
	// and the picker pins them to its top every time it opens.
	myself *jira.User

	width, height int

	// loading counts nothing more than "a request is out": one page at a time
	// is requested, and the flag is what stops a held-down j from asking for
	// the same page repeatedly.
	loading bool
	// refreshing records that a request is revalidating data already on
	// screen. It is not loading: rows the user can read stay up and stay
	// usable, and the indicator says only that something newer is on its way.
	refreshing bool
	// offline records that the site could not be reached at all. It is a
	// state rather than an event -- cached rows stay browsable behind it --
	// so it is shown until a request succeeds, not until a key is pressed.
	offline bool
	// pageFailed records that a request for rows failed. Without it every
	// motion near the end would re-fire the same failing request, turning a
	// held-down j into a retry storm the user never asked for. R clears it,
	// and so does asking for a different query.
	pageFailed bool

	// nextPage continues the result set, empty when there is no page after
	// what is loaded. The endpoint reports no total, so how many work items
	// match is not knowable without walking every page -- which is exactly
	// what paging on demand exists to avoid.
	nextPage string
	isLast   bool

	// status is the last failure, shown in the status line rather than in a
	// modal so the list underneath stays readable and usable.
	status error
	// notice is feedback from the last successful action. The next keypress
	// clears it so confirmations do not displace the normal status forever.
	notice           string
	noticeGeneration uint64
	// err is a failure that startup cannot continue past -- today, only a
	// configured column that names no field on this site. It is returned from
	// Run so the message lands on stderr after the terminal is restored.
	err error

	now func() time.Time

	editorCommand []string
	editorExec    EditorExec
	shellExec     EditorExec
	editorRequest uint64
	// editorOpening records that an editor has been asked for and has not yet
	// taken the terminal. It is the window Esc can still cancel in, and it is
	// deliberately narrow: once the editor has opened, what comes back is
	// written text rather than an intention.
	editorOpening bool

	drafts                    map[draftKey]string
	pendingDescription        string
	pendingDescriptionRequest uint64

	copyText func(string) error
	openURL  func(string) error

	openFile        func(string) error
	downloadDir     string
	download        *download
	downloadRequest uint64

	// preview is the fullscreen image overlay, nil when it is closed.
	preview *imagePreview
	// pager is a finished shell command's output, nil when none is up.
	pager *pager
	// colorProfile is what the terminal can show, which the preview draws
	// its colours down to.
	colorProfile termenv.Profile
	// renderer is how the preview draws, terminal what it was chosen for,
	// and writeGraphics and cellSize how a kitty preview reaches and
	// measures the terminal.
	renderer      renderer
	terminal      Terminal
	writeGraphics func(string)
	cellSize      func() (int, int)
}

// New builds the root model. When Pin is set, detail opens full-width with the
// list hidden; gl reveals it.
func New(opts Options) (*Model, error) {
	if opts.Client == nil {
		return nil, errors.New("ui: no Jira client")
	}
	cfg := opts.Config
	if cfg == nil {
		cfg = config.Defaults()
	}
	bindings, err := cfg.Bindings()
	if err != nil {
		return nil, err
	}
	editorCommand, err := cfg.ResolveEditor(os.Getenv)
	if err != nil {
		return nil, err
	}
	editorExec := opts.EditorExec
	if editorExec == nil {
		editorExec = tea.ExecProcess
	}
	shellExec := opts.ShellExec
	if shellExec == nil {
		shellExec = shellExecDefault
	}
	copyText := opts.Copy
	if copyText == nil {
		copyText = copyToClipboard
	}
	openURL := opts.OpenURL
	if openURL == nil {
		openURL = openWithSystem
	}
	openFile := opts.OpenFile
	if openFile == nil {
		openFile = openWithSystem
	}
	downloadDir := opts.DownloadDir
	if downloadDir == "" {
		downloadDir = defaultDownloadDir()
	}
	writeGraphics := opts.WriteGraphics
	if writeGraphics == nil {
		writeGraphics = func(string) {}
	}
	measureCell := opts.CellSize
	if measureCell == nil {
		measureCell = cellSize
	}
	debounce := opts.SearchDebounce
	if debounce <= 0 {
		debounce = defaultSearchDebounce
	}
	m := &Model{
		client:        opts.Client,
		cfg:           cfg,
		store:         store{cache: opts.Cache, site: cfg.SiteURL()},
		bindings:      bindings,
		dispatch:      NewDispatcher(bindings),
		help:          NewHelp(bindings),
		query:         cfg.DefaultQuery,
		view:          cfg.View,
		loading:       true,
		listVisible:   true,
		pin:           opts.Pin,
		jumps:         newJumplist(),
		now:           time.Now,
		editorCommand: editorCommand,
		editorExec:    editorExec,
		shellExec:     shellExec,
		drafts:        make(map[draftKey]string),
		copyText:      copyText,
		openURL:       openURL,
		openFile:      openFile,
		downloadDir:   downloadDir,
		colorProfile:  lipgloss.ColorProfile(),
		renderer:      chooseRenderer(cfg.Images, opts.Terminal),
		terminal:      opts.Terminal,
		writeGraphics: writeGraphics,
		cellSize:      measureCell,

		searchDebounce: debounce,
	}
	if opts.Pin != "" {
		m.listVisible = false
		m.detailVisible = true
		m.focus = PaneDetail
	}
	return m, nil
}

// SetNow replaces the clock. Relative timestamps are the only thing in the UI
// that depends on the time, and a test that asserts on "3h" needs to say when
// now is.
func (m *Model) SetNow(now func() time.Time) { m.now = now }

// Err is the failure that ended the session, nil for a clean quit.
func (m *Model) Err() error { return m.err }

// Init asks the cache for the field metadata. Columns are configured by
// display name and the API wants ids, so nothing can be searched for until
// this lands -- which is why the ~24h tier is what makes startup instant: the
// alternative is a round trip before the first row can even be requested.
func (m *Model) Init() tea.Cmd {
	if m.pin == "" {
		return m.loadFields()
	}
	return tea.Batch(m.loadFields(), m.openKey(m.pin, true))
}

// fieldsMsg carries the site's field metadata, or the failure to get it.
type fieldsMsg struct {
	fields []jira.Field
	err    error
}

// pageMsg carries one page of search results. The query is echoed back so a
// response that arrives after the query changed can be recognised as stale,
// and first distinguishes a fresh result set from a continuation.
type pageMsg struct {
	query string
	// fields is what was asked for. Cached columns can be superseded by the
	// metadata that revalidated them, and a page fetched against the old field
	// set is then answering a question no longer being asked.
	fields []string
	first  bool
	result *jira.SearchResult
	err    error
}

func (m *Model) fetchFields() tea.Cmd {
	client := m.client
	return func() tea.Msg {
		fields, err := client.Fields(context.Background())
		return fieldsMsg{fields: fields, err: err}
	}
}

// fetchPage asks Jira for one page, and caches a first page that came back.
func (m *Model) fetchPage(pageToken string) tea.Cmd {
	client, query, st := m.client, m.query, m.store
	opts := m.searchOptions(pageToken)
	first := pageToken == ""
	return func() tea.Msg {
		result, err := client.Search(context.Background(), opts)
		if err == nil {
			st.putPage(opts, result)
		}
		return pageMsg{query: query, fields: opts.Fields, first: first, result: result, err: err}
	}
}

// searchOptions is what this model asks for. Only the fields behind displayed
// columns are requested: that coupling is the point of resolving columns at
// all, and it means adding a column to config fetches it without a code
// change. It is also half of the cache key, so the two cannot drift.
func (m *Model) searchOptions(pageToken string) jira.SearchOptions {
	return jira.SearchOptions{
		JQL:        m.query,
		Fields:     m.searchFields(),
		PageToken:  pageToken,
		MaxResults: pageSize,
	}
}

// searchFields is what a search asks for: the columns' fields, and on the
// board the status and the rank as well, since the lanes are statuses and the
// cards in them are in rank order whether or not a column shows either.
func (m *Model) searchFields() []string {
	fields := ColumnFields(m.columns)
	if m.view != config.ViewBoard {
		return fields
	}
	for _, f := range []string{"status", m.rankField} {
		if f != "" && !slices.Contains(fields, f) {
			fields = append(fields, f)
		}
	}
	return fields
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.list.rows = m.rows()
		m.list.clamp()
		m.resizePanes()
		return m, m.placePreview()

	case tea.KeyMsg:
		return m, m.handleKey(msg)

	case cachedFieldsMsg:
		return m, m.handleCachedFields(msg)

	case cachedPageMsg:
		return m, m.handleCachedPage(msg)

	case clearedMsg:
		return m, m.handleCleared(msg)

	case fieldsMsg:
		return m, m.handleFields(msg)

	case pageMsg:
		return m, m.handlePage(msg)

	case rowMsg:
		return m, m.handleRow(msg)

	case detailMsg:
		accepted, childrenCmd := m.detail.handle(m.client, msg)
		if accepted && msg.err == nil {
			// The detail read is the live one; the row beside it came from a
			// cached search. Where they disagree, the live read is right.
			m.list.refresh(msg.issue)
		}
		if accepted && m.pendingDescription != "" && msg.request != m.pendingDescriptionRequest {
			m.pendingDescription = ""
		}
		if accepted && msg.err == nil && msg.request == m.pendingDescriptionRequest && m.pendingDescription != "" && m.detail.issue != nil && m.detail.issue.Key == m.pendingDescription {
			key := m.pendingDescription
			m.pendingDescription = ""
			return m, tea.Batch(childrenCmd, m.openEditor(writeDescription, key))
		}
		if accepted && msg.err != nil {
			m.pendingDescription = ""
		}
		return m, childrenCmd

	case commentsMsg:
		if m.detail.handleComments(msg) && msg.err != nil {
			m.status = msg.err
		}
		return m, nil

	case childrenMsg:
		if m.detail.handleChildren(msg) && msg.err != nil {
			m.status = msg.err
		}
		return m, nil

	case detailTickMsg:
		return m, m.detail.handleTick(msg)

	case editorStartMsg:
		return m, m.handleEditorStart(msg)

	case editorDoneMsg:
		return m, m.handleEditorDone(msg)

	case editorReadMsg:
		return m, m.handleEditorRead(msg)

	case writeDoneMsg:
		return m, m.handleWriteDone(msg)

	case transitionsMsg:
		return m, m.handleTransitions(msg)

	case transitionDoneMsg:
		return m, m.handleTransitionDone(msg)

	case usersMsg:
		return m, m.handleUsers(msg)

	case assignSearchMsg:
		return m, m.handleAssignSearch(msg)

	case assignDoneMsg:
		return m, m.handleAssignDone(msg)

	case shellDoneMsg:
		return m, m.handleShellDone(msg)

	case integrationMsg:
		return m, m.handleIntegration(msg)

	case downloadMsg:
		return m, m.handleDownload(msg)

	case sixelMsg:
		return m, m.handleSixel(msg)

	case downloadTickMsg:
		return m, m.handleDownloadTick(msg)

	case cachedLayoutMsg:
		return m, m.handleCachedLayout(msg)

	case layoutMsg:
		return m, m.handleLayout(msg)
	}
	return m, nil
}

// handleKey routes a keypress through the dispatcher and acts on what it
// resolved to. Ctrl-C is the one exception, because a program that can be
// wedged out of quitting is a program that has to be killed from another
// terminal.
func (m *Model) handleKey(msg tea.KeyMsg) tea.Cmd {
	if msg.Type == tea.KeyCtrlC {
		return tea.Quit
	}
	m.notice = ""
	m.noticeGeneration++
	key := msg.String()
	// Terminals encode Ctrl-i as Tab. In normal mode the configured vim
	// binding wins; in text modes the same byte remains a completion key.
	if msg.Type == tea.KeyCtrlI && !m.dispatch.InText() {
		key = "ctrl+i"
	}
	switch result := m.dispatch.Dispatch(key); result.Kind {
	case ResultText:
		return m.handleText(result.Key)
	case ResultAction:
		return m.handleAction(result.Action, result.Count)
	}
	return nil
}

// handleText feeds a keypress to whichever widget is taking keys: the picker
// while one is open, otherwise the prompt. The dispatcher reports text only
// while a mode was entered by an action, and the actions that enter one are the
// actions that open a widget.
func (m *Model) handleText(key string) tea.Cmd {
	if m.picker != nil {
		before := m.picker.text()
		if m.picker.handle(key) {
			return m.chooseFromPicker()
		}
		if m.picker.serverFiltered && m.picker.text() != before {
			// The set on screen belongs to the filter that produced it, so a
			// changed filter is a question for the server rather than something
			// to narrow locally.
			return m.debounceUserSearch()
		}
		return nil
	}
	if m.prompt == nil {
		// The mode and the widget have come apart. The mode is the wrong one,
		// since there is nothing on screen for these keys to be typed into.
		m.dispatch.Reset()
		return nil
	}
	if key == "tab" {
		// Some arguments can only be completed against Jira. The fetch is asked
		// for before the widget sees the key, so that completion itself stays
		// synchronous and the answer is always a live one.
		if cmd := m.liveCompletion(m.prompt.text()); cmd != nil {
			return cmd
		}
	}
	if !m.prompt.handle(key) {
		return nil
	}
	line, mode, jira := m.prompt.text(), m.prompt.mode, m.prompt.jira
	m.closePrompt()
	if jira {
		return m.runJiraSearch(line)
	}
	if mode == ModeSearch {
		return m.runSearch(line)
	}
	m.history.add(line)
	return m.runCommand(line)
}

// openPrompt puts a line up to be typed into. Whatever was last reported has
// been read or it has not; either way it is not what the user is typing about.
func (m *Model) openPrompt(p *prompt) tea.Cmd {
	// A line typed under a full-screen overlay is a line typed blind.
	m.help.Hide()
	m.status = nil
	m.prompt = p
	return nil
}

// closePrompt puts the widget away and the dispatcher back in normal mode, so
// that submitting and cancelling leave the same state behind. Reset is
// idempotent, which is what lets Esc -- already resolved to normal mode by the
// dispatcher before any widget saw it -- come through here like anything else.
func (m *Model) closePrompt() {
	m.prompt = nil
	m.dispatch.Reset()
}

func (m *Model) handleAction(action config.Action, count int) tea.Cmd {
	if m.preview != nil {
		return m.handlePreviewAction(action)
	}
	if m.pager != nil {
		return m.handlePagerAction(action, count)
	}
	if action == config.ActionNormalMode {
		// Esc is resolved ahead of every widget, the overlay included: dismissing
		// the overlay is one of the things it does rather than all it does, since
		// an overlay over a picker or a pending editor would otherwise spend the
		// keypress the user meant for what is underneath.
		//
		// It abandons whatever was being typed, chosen or waited on, and hides
		// the search marks as :noh does, as a Neovim config commonly maps Esc
		// to. Everything else -- the rows, the query, the search pattern that
		// n and N go on using -- is left alone. Nothing is applied on the way out.
		m.help.Hide()
		m.search.hidden = true
		m.cancelDownload()
		m.cancelPendingWrite()
		m.closePicker()
		m.closePrompt()
		return nil
	}
	// Every other action the overlay answers to -- only its own key -- gets
	// first refusal, so what is behind the overlay is not driven blind.
	if m.help.HandleAction(action) {
		return nil
	}
	switch action {
	case config.ActionCommandline:
		return m.openPrompt(m.newCommandPrompt())
	case config.ActionSearchInPane:
		return m.openPrompt(m.newSearchPrompt())
	case config.ActionSearchJira:
		return m.openPrompt(newJiraSearchPrompt())
	case config.ActionSearchNext:
		return m.moveToMatch(1, max(count, 1), false)
	case config.ActionSearchPrev:
		return m.moveToMatch(-1, max(count, 1), false)
	case config.ActionClosePane:
		return m.closePane()
	case config.ActionQuit:
		return tea.Quit
	case config.ActionOpen:
		if m.focus == PaneDetail && m.detail.open && m.detail.tab == tabComments {
			return m.openFocusedInBrowser()
		}
		if m.focus == PaneDetail && m.detail.open && m.detail.relatedTab() {
			if key := m.detail.selectedRelatedKey(); key != "" {
				m.detail.setTab(tabInfo)
				return m.openKey(key, true)
			}
			return nil
		}
		if m.focus == PaneDetail && m.detail.open && m.detail.tab == tabAttachments {
			return m.openSelected()
		}
		return m.openDetail()
	case config.ActionGoAttachments:
		m.goAttachments()
		return nil
	case config.ActionPreview:
		return m.previewSelected()
	case config.ActionPaneLeft:
		m.moveFocus(PaneList)
		return nil
	case config.ActionPaneRight:
		m.moveFocus(PaneDetail)
		return nil
	case config.ActionPaneZoom:
		m.toggleZoom()
		return nil
	case config.ActionGoList:
		m.goList()
		return nil
	case config.ActionToggleView:
		return m.toggleView()
	case config.ActionGoDetail:
		m.goDetail()
		return nil
	case config.ActionPrevTab:
		m.cycleTab(-1)
		return nil
	case config.ActionNextTab:
		m.cycleTab(1)
		return nil
	case config.ActionJumpBack:
		return m.jumpBack(count)
	case config.ActionJumpFwd:
		return m.jump(1, count)
	case config.ActionReload:
		return m.reload()
	case config.ActionComment:
		return m.beginWrite(writeComment)
	case config.ActionEditDesc:
		return m.beginWrite(writeDescription)
	case config.ActionTransition:
		return m.beginTransitionPicker()
	case config.ActionAssign:
		return m.beginAssignPicker()
	case config.ActionYankKey:
		return m.copyFocused(false)
	case config.ActionYankURL:
		return m.copyFocused(true)
	case config.ActionOpenBrowser:
		return m.openFocusedInBrowser()
	}

	// A key bound straight to a transition name carries the name in the action
	// itself, because whether the site has such a transition -- and whether it
	// is available on this item now -- is only answerable live.
	if name, ok := action.TransitionName(); ok {
		return m.beginNamedTransition(name)
	}

	listVisible, detailVisible := m.visiblePanes()
	if m.focus == PaneDetail && detailVisible && m.detail.open && !m.detail.loading {
		m.detail.move(action, count)
		return nil
	}
	if !listVisible {
		return nil
	}
	before := m.list.cursor
	if m.view == config.ViewBoard {
		m.moveOnBoard(action, count)
	} else {
		m.list.move(action, count)
	}
	if m.list.cursor == before {
		return nil
	}
	m.detail.selectionMoved()
	return m.maybePage()
}

func (m *Model) openDetail() tea.Cmd {
	if len(m.list.issues) == 0 || m.list.cursor >= len(m.list.issues) {
		return nil
	}
	m.listVisible = true
	return m.openKey(m.list.issues[m.list.cursor].Key, true)
}

// reload is R. Which panes it reloads is the reload setting: by default only
// the focused one, so rereading the item being read does not throw away the
// list position underneath it.
func (m *Model) reload() tea.Cmd {
	both := m.cfg.Reload == config.ReloadBoth
	detail := m.detail.open && (both || m.focus == PaneDetail)
	var cmds []tea.Cmd
	if both || !detail {
		cmds = append(cmds, m.reloadList())
		if m.view == config.ViewBoard && m.layoutFor != (boardTarget{}) {
			// The board's columns are part of what is on screen, and R is
			// what the user presses when they do not believe it.
			cmds = append(cmds, m.fetchLayout(m.layoutFor))
		}
	}
	if detail {
		m.status = nil
		cmds = append(cmds, m.detail.reread(m.client)...)
		cmds = append(cmds, m.detail.tick())
	}
	return tea.Batch(cmds...)
}

// reloadList discards the loaded rows and runs the query again from the top,
// going to Jira rather than to the cache: R is what the user presses when they
// do not believe what is on screen, and a stored copy of it is no answer.
func (m *Model) reloadList() tea.Cmd {
	if m.columns == nil {
		// The field metadata never arrived, so there is nothing to reload but
		// the metadata itself.
		m.loading, m.status = true, nil
		return m.fetchFields()
	}
	m.list = list{rows: m.rows()}
	m.beginQuery()
	return m.fetchPage("")
}

// closePane closes detail when it exists and quits when the list is the last
// pane. Both q and :q come through this one decision.
func (m *Model) closePane() tea.Cmd {
	if m.focus == PaneDetail && m.detail.open {
		m.detail.close()
		m.detailVisible = false
		m.listVisible = true
		m.zoomed = false
		m.focus = PaneList
		m.resizePanes()
		return nil
	}
	if m.focus == PaneList && m.detail.open {
		m.listVisible = false
		m.detailVisible = true
		m.zoomed = false
		m.focus = PaneDetail
		m.resizePanes()
		return nil
	}
	return tea.Quit
}

// newCommandPrompt opens the commandline over the session's history and the
// command table's own completions.
func (m *Model) newCommandPrompt() *prompt {
	// The walk belongs to the line about to be typed, not to the session.
	m.history.reset()
	return &prompt{mode: ModeCommand, sigil: ":", history: &m.history, complete: m.completeCommandLine}
}

// newSearchPrompt opens the in-pane search line. It completes nothing: the
// candidates would be the rows themselves, which is what the search is for.
func (m *Model) newSearchPrompt() *prompt {
	return &prompt{mode: ModeSearch, sigil: "/"}
}

// newJiraSearchPrompt opens the line whose text is sent to Jira. Its sigil
// spells out the JQL it becomes, so that it is never mistaken for the local /.
func newJiraSearchPrompt() *prompt {
	return &prompt{mode: ModeSearch, sigil: "text ~ ", jira: true}
}

// runQuery puts a different JQL on screen. Unlike reload it does not empty the
// list first: a query the server rejects must leave the rows the user was
// reading up, and a query it accepts replaces them when its own page lands.
//
// It goes through the cache like any other view. R is the one thing that
// bypasses it, because R is what the user presses when they do not believe
// what is on screen.
func (m *Model) runQuery(query string) tea.Cmd {
	if query != m.query && m.filter != "" {
		// A new query is a new list. A filter kept from the last one would
		// hide rows for a reason the user has stopped thinking about.
		m.setFilter("")
	}
	m.query = query
	m.beginQuery()
	if m.columns == nil {
		// Nothing can be asked for until the field metadata resolves. What is
		// already in flight for it will run this query when it lands, because
		// it reads the query from the model rather than carrying its own.
		return nil
	}
	return m.loadPage()
}

// beginQuery forgets everything that described the result set that was on
// screen, which is what R and :jql both have to do before the first page of
// the next one can arrive. It leaves the rows alone: whether they stay up
// while the answer is fetched is the caller's decision, and the two callers
// decide differently.
func (m *Model) beginQuery() {
	m.nextPage, m.isLast = "", false
	m.status, m.pageFailed = nil, false
	m.loading, m.refreshing = true, false
}

// clearCache empties the store and runs the current view again, so the next
// thing on screen came from Jira. It is what :cache clear binds to.
//
// The delete runs in a command rather than here: another session may hold the
// write lock, and waiting for it on the update loop is a UI that has stopped
// repainting for as long as that takes.
func (m *Model) clearCache() tea.Cmd {
	st := m.store
	return tea.Batch(func() tea.Msg { return clearedMsg{err: st.clear()} }, m.reload())
}

// clearedMsg reports what emptying the store came to. The refetch it triggers
// does not wait for it: a cache that refused to empty is a cache the refetch
// overwrites anyway.
type clearedMsg struct{ err error }

func (m *Model) handleCleared(msg clearedMsg) tea.Cmd {
	if msg.err != nil {
		m.status = msg.err
	}
	return nil
}

// maybePage requests the next page when the selection has come close to the
// end of what is loaded. One request is allowed to be outstanding, which is
// what keeps a held-down motion from asking for the same page several times.
func (m *Model) maybePage() tea.Cmd {
	if m.loading || m.isLast || m.pageFailed || m.columns == nil || !m.wantsMore() {
		return nil
	}
	m.loading = true
	return m.fetchPage(m.nextPage)
}

// wantsMore reports that the next page should be on its way, which the board
// and the list decide differently.
func (m *Model) wantsMore() bool {
	if m.filter != "" {
		// A filtered list is short by design, so the selection is always near
		// its end. That is no sign of wanting more, and reading it as one
		// would page through an unbounded result set.
		return len(m.list.all) < filterEagerRows
	}
	if m.view == config.ViewBoard {
		return m.boardWantsMore()
	}
	return m.list.wantsMore()
}

func (m *Model) handleFields(msg fieldsMsg) tea.Cmd {
	if msg.err != nil {
		// An item held for the metadata is read without it, rather than not
		// at all: its sprint is the only thing the metadata was wanted for.
		held := m.detail.useFields(m.client, m.detail.sprintField)
		if jira.IsOffline(msg.err) {
			m.offline = true
		}
		if m.columns != nil {
			// A failed revalidation of metadata we already have is not worth a
			// status line: the columns on screen are still usable, and the
			// search that matters reports its own failure.
			return held
		}
		// Metadata we could not fetch is a transient failure, not a broken
		// config: say so, leave the UI up, and let R try again.
		m.loading, m.status = false, msg.err
		return held
	}
	m.offline = false
	columns, err := ResolveColumns(m.cfg.Columns, msg.fields)
	if err != nil {
		// A column naming no field is a config mistake that every subsequent
		// search would repeat, so it ends the session naming the offending
		// column rather than being retried forever in a status line.
		m.err = err
		return tea.Quit
	}
	before, asked := m.columns, m.searchFields()
	m.columns, m.rankField = columns, RankField(msg.fields)
	held := m.detail.useFields(m.client, SprintField(msg.fields))
	m.store.putFields(msg.fields)
	if before == nil {
		return tea.Batch(m.loadPage(), held)
	}
	if slices.Equal(asked, m.searchFields()) {
		// The cached columns were right, so the search already in flight is
		// asking for the correct fields and nothing needs re-requesting.
		return held
	}
	// The site's fields moved under the cached ones, so what was asked for is
	// not what is wanted.
	m.list.rows = m.rows()
	return tea.Batch(m.fetchPage(""), held)
}

func (m *Model) handlePage(msg pageMsg) tea.Cmd {
	if msg.query != m.query || !slices.Equal(msg.fields, m.searchFields()) {
		// The query or the columns moved on while this was in flight; its rows
		// belong to a list that is no longer on screen.
		return nil
	}
	m.loading, m.refreshing = false, false
	if msg.err != nil {
		// The rows are left alone. A failed refresh over data the user is
		// reading is a note in the status line, not an empty pane.
		m.status = msg.err
		m.offline = jira.IsOffline(msg.err)
		// Any failure closes the door on re-firing this request from a motion,
		// first page or not. A rejected :jql leaves the previous query's rows
		// up, and a motion over rows that are still there would otherwise ask
		// for the rejected query again on every j.
		m.pageFailed = true
		return nil
	}
	m.status, m.offline = nil, false
	// Taken as given: the client already reconciles IsLast with whether there
	// is a token to follow, and re-deriving it here would only invite the two
	// answers to drift apart.
	m.applyPage(msg.result, msg.first)
	return tea.Batch(m.maybePage(), m.ensureLayout())
}

// applyPage puts a result on screen. A first page replaces what is there,
// keeping the user on the row they were reading: the fresh result set is a
// different list, so the selection is restored by work item key rather than by
// index, which would silently move them to a neighbour.
func (m *Model) applyPage(result *jira.SearchResult, first bool) {
	m.nextPage, m.isLast = result.NextPageToken, result.IsLast

	var where anchor
	if first {
		where = m.list.anchor()
		m.list.all = nil
	}
	for i := range result.Issues {
		m.list.all = append(m.list.all, &result.Issues[i])
	}
	m.refilter()
	m.list.rows = m.rows()
	if first {
		m.list.restore(where)
		return
	}
	m.list.clamp()
}

// rows is how many issues fit between the column header and the status line,
// inside the pane's frame.
func (m *Model) rows() int { return max(m.height-2-frameWidth, 0) }

func (m *Model) View() string {
	if m.preview != nil {
		return m.previewView()
	}
	if m.pager != nil {
		return m.pagerView()
	}
	if m.help.Visible() {
		return m.help.String()
	}
	listVisible, detailVisible := m.visiblePanes()
	if listVisible && detailVisible {
		return m.twoPaneView()
	}
	footer := m.footer()
	bodyRows := max(m.height-len(footer), 0)
	var lines []string
	if detailVisible {
		lines = boxed(m.detail.view(m.search.shown()), m.width, bodyRows, m.detailTitle(), m.paneHint(config.ActionPaneRight), true)
	} else {
		lines = boxed(m.listPane(inner(m.width), inner(bodyRows)), m.width, bodyRows, m.listTitle(),
			m.paneHint(config.ActionPaneLeft), true)
	}
	for len(lines) < bodyRows {
		lines = append(lines, "")
	}
	if len(lines) > bodyRows {
		lines = lines[:bodyRows]
	}
	return strings.Join(append(m.whichKeyFloat(lines), footer...), "\n")
}

func (m *Model) paneWidths() (int, int) {
	left := m.width * 45 / 100
	return left, m.width - left
}

// listTitle names the work items pane, as the reference TUI does, after the
// view it is drawn in. The detail pane is named for the item in it, since that
// is what a user looking at two panes needs to tell them apart.
func (m *Model) listTitle() string {
	if m.view != config.ViewBoard {
		return "Work Items"
	}
	if m.layout != nil && m.layout.Name != "" {
		return "Board · " + m.layout.Name
	}
	return "Board"
}

// paneHint is the key that moves focus to a pane, drawn in its frame so the
// way to reach a pane is on the pane itself. An unbound action has no hint:
// the frame must not advertise a key that does nothing.
func (m *Model) paneHint(a config.Action) string {
	keys, ok := m.bindings.Display(a)
	if !ok {
		return ""
	}
	return keys
}

func (m *Model) detailTitle() string {
	if m.detail.key != "" {
		return m.detail.key
	}
	return "Detail"
}

func (m *Model) resizePanes() {
	if !m.detail.open {
		return
	}
	listVisible, detailVisible := m.visiblePanes()
	width := m.width
	if listVisible && detailVisible {
		_, width = m.paneWidths()
	} else if !detailVisible && m.listVisible && m.detailVisible {
		// The detail is hidden by a list zoom. Keep its split layout current so
		// restoring the split never flashes stale wrapping.
		_, width = m.paneWidths()
	}
	m.detail.resize(inner(width), inner(max(m.height-len(m.footer()), 0)))
}

func (m *Model) twoPaneView() string {
	footer := m.footer()
	bodyRows := max(m.height-len(footer), 0)
	leftWidth, rightWidth := m.paneWidths()
	left := boxed(m.listPane(inner(leftWidth), inner(bodyRows)), leftWidth, bodyRows,
		m.listTitle(), m.paneHint(config.ActionPaneLeft), m.focus == PaneList)
	right := boxed(m.detail.view(m.search.shown()), rightWidth, bodyRows, m.detailTitle(),
		m.paneHint(config.ActionPaneRight), m.focus == PaneDetail)

	lines := make([]string, bodyRows)
	for i := range bodyRows {
		l, r := "", ""
		if i < len(left) {
			l = left[i]
		}
		if i < len(right) {
			r = right[i]
		}
		if pad := leftWidth - ansi.StringWidth(l); pad > 0 {
			l += strings.Repeat(" ", pad)
		}
		lines[i] = l + r
	}
	return strings.Join(append(m.whichKeyFloat(lines), footer...), "\n")
}

func (m *Model) listPane(width, rows int) []string {
	if m.view == config.ViewBoard {
		return m.boardPane(width, rows)
	}
	numWidth := numberWidth(len(m.list.issues))
	widths := layout(m.columns, m.list.issues, m.now(), max(width-gutterWidth-numWidth, 0))
	lines := make([]string, 0, rows)
	if len(m.columns) > 0 && rows > 0 {
		lines = append(lines, fitWidth(header(m.columns, widths, numWidth), width))
	}
	if len(m.list.issues) > 0 {
		lines = append(lines, m.rowLines(widths, numWidth, width)...)
	} else {
		lines = append(lines, fitWidth(m.emptyMessage(), width))
	}
	if len(lines) > rows {
		lines = lines[:rows]
	}
	return lines
}

// emptyMessage is what the work items pane says when it has no rows, in
// either view.
func (m *Model) emptyMessage() string {
	switch {
	case m.loading:
		return "Loading…"
	case m.status != nil:
		return "The query did not run."
	case m.filter != "" && len(m.list.all) > 0:
		return fmt.Sprintf("No loaded work items match the filter %q.", m.filter)
	default:
		return "No work items match this query."
	}
}

// emptyPane is the board with nothing to draw on it.
func (m *Model) emptyPane(width, rows int) []string {
	if rows <= 0 {
		return nil
	}
	return []string{fitWidth(m.emptyMessage(), width)}
}

// footer is the bottom of the screen: the line being typed if one is, and
// above it the completion candidates when the last Tab could not choose
// between them.
func (m *Model) footer() []string {
	if m.picker != nil {
		// The picker sits above the status line rather than over the panes: the
		// item being transitioned has to stay readable while it is chosen.
		return append(m.picker.lines(m.width), m.statusLine())
	}
	if m.prompt == nil {
		return []string{m.statusLine()}
	}
	line := m.fit(m.prompt.render())
	if note := m.prompt.note; note != "" {
		return []string{m.fit(errorStyle.Render(note)), line}
	}
	if len(m.prompt.candidates) > 0 {
		return []string{m.fit(statusStyle.Render(strings.Join(m.prompt.candidates, "  "))), line}
	}
	return []string{line}
}

// rowLines draws the visible rows. The selected one is a solid band the width
// of the pane, so it reads as selected even where it has no text; the others
// are drawn cell by cell in their columns' own colours.
func (m *Model) rowLines(widths []int, numWidth, width int) []string {
	now := m.now()
	visible := m.list.visible()
	lines := make([]string, 0, len(visible))
	for i, issue := range visible {
		index := m.list.top + i
		cells := func(c int) string { return m.columns[c].Render(issue, now) }
		number := numberCell(strconv.Itoa(index+1), numWidth)

		if index == m.list.cursor {
			text := SelectedMarker + number + row(m.columns, widths, cells)
			text = fitWidth(text, width)
			if pad := width - ansi.StringWidth(text); pad > 0 {
				text += strings.Repeat(" ", pad)
			}
			lines = append(lines, highlight(text, m.search.shown(), selectedStyle, selectedMatchStyle))
			continue
		}
		text := strings.Repeat(" ", gutterWidth) + noteStyle.Render(number) +
			styledRow(m.columns, widths, cells)
		lines = append(lines, fitWidth(text, width))
	}
	return lines
}

// statusLine reports action feedback if there is any, and otherwise where the
// selection is and what query put it there. Errors live here rather than in a
// modal: a modal has to be dismissed before the list can be looked at again.
func (m *Model) statusLine() string {
	if m.status != nil {
		return m.withPending(errorStyle.Render(m.fit(m.withOfflineMarker(m.status.Error()))))
	}
	if m.download != nil {
		return m.withPending(statusStyle.Render(m.fit(m.withOfflineMarker(m.downloadProgress()))))
	}
	if m.notice != "" {
		return m.withPending(statusStyle.Render(m.fit(m.withOfflineMarker(m.notice))))
	}
	var b strings.Builder
	if m.view == config.ViewBoard {
		b.WriteString(m.boardPosition())
		if b.Len() > 0 && !m.isLast {
			b.WriteString("+")
		}
	} else if n := len(m.list.issues); n > 0 {
		// A trailing + says there is more behind the last loaded row. The
		// endpoint reports no total, and inventing one by counting loaded rows
		// would claim a result set is smaller than it is.
		fmt.Fprintf(&b, "%d/%d", m.list.cursor+1, n)
		if !m.isLast {
			b.WriteString("+")
		}
	}
	if m.filter != "" {
		// Said beside the count it explains: 2/3 of a fifty-row query reads
		// as a bug until the filter that hid the rest is on the same line.
		if b.Len() > 0 {
			b.WriteString(" ")
		}
		fmt.Fprintf(&b, "filter %q", m.filter)
	}
	if m.loading {
		if b.Len() > 0 {
			b.WriteString(" ")
		}
		// Refreshing and loading are different claims: one says rows are on
		// the way, the other says the rows already up are being checked.
		if m.refreshing {
			b.WriteString("refreshing…")
		} else {
			b.WriteString("loading…")
		}
	}
	if b.Len() > 0 {
		b.WriteString("  ")
	}
	b.WriteString(m.query)
	return m.withPending(statusStyle.Render(m.fit(m.withOfflineMarker(b.String()))))
}

// withPending writes the half-typed keys into the right end of the status
// line, as vim does: a prefix like ctrl+w swallows the next keypress, so the
// fact that one is in flight has to be visible, and the way out of it -- Esc,
// or finishing the sequence -- is then a decision rather than a guess. The
// left text is truncated rather than the indicator: what is being typed now
// matters more than the tail of a long query.
func (m *Model) withPending(line string) string {
	pending := m.pendingKeys()
	if pending == "" || m.width <= 0 {
		return line
	}
	keys := pendingStyle.Render(pending)
	room := m.width - ansi.StringWidth(pending) - 1
	if room < 1 {
		return line
	}
	line = ansi.Truncate(line, room, "…")
	return line + strings.Repeat(" ", room-ansi.StringWidth(line)+1) + keys
}

// pendingKeys is the unfinished keypress: the count typed so far and the keys
// of a sequence that has not resolved, in the order they were struck.
func (m *Model) pendingKeys() string {
	var b strings.Builder
	if n := m.dispatch.Count(); n > 0 {
		fmt.Fprintf(&b, "%d", n)
	}
	b.WriteString(m.dispatch.Pending())
	return b.String()
}

// withOfflineMarker prefixes the offline state, which outlives any one failure: while the
// site is unreachable the rows on screen are cached ones, and that is worth
// saying for as long as it is true.
func (m *Model) withOfflineMarker(line string) string {
	if !m.offline {
		return line
	}
	return "[offline] " + line
}

// fit truncates a free-text line to the terminal width, so a long JQL or a
// long error message cannot wrap and push the layout off screen.
func (m *Model) fit(s string) string {
	if m.width <= 0 {
		return s
	}
	return ansi.Truncate(s, m.width, "…")
}

var _ tea.Model = (*Model)(nil)

// Run starts the event loop. The alternate screen is entered and left by
// bubbletea, which is what restores the terminal on a clean quit, on a failed
// query, and on a panic alike -- there is no ANSI cleanup of our own to get
// wrong.
//
// The terminal is asked what it can draw images with first, while its answer
// can still be read as an answer rather than as keys.
func Run(opts Options) error {
	if opts.Config != nil {
		opts.Terminal = probeTerminal(opts.Config.Images)
	}
	out := &output{File: os.Stdout}
	graphics := newGraphicsQueue(out)
	opts.WriteGraphics = graphics.send
	m, err := New(opts)
	if err != nil {
		graphics.close()
		return err
	}
	_, err = tea.NewProgram(m, tea.WithAltScreen(), tea.WithOutput(out)).Run()
	// However the session ended -- ctrl+c included, which quits from under
	// the overlay -- an image still in the terminal goes, and is gone before
	// jt exits.
	m.closePreview()
	graphics.close()
	if err != nil {
		return err
	}
	return m.Err()
}
