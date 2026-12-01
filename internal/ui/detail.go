package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/nikhil-sharma-b/jira-tui/internal/adf"
	"github.com/nikhil-sharma-b/jira-tui/internal/config"
	"github.com/nikhil-sharma-b/jira-tui/internal/jira"
)

var detailFields = []string{
	"summary", "status", "assignee", "reporter", "priority", "issuetype",
	"labels", "created", "updated", "description", "attachment", "issuelinks",
	"subtasks", "parent",
}

// detailTab is one page of the detail pane. The tabs are the jiratui set, less
// Related, which has no counterpart in what jt fetches. Opening the pane starts
// every request the tabs need, so switching tabs does not start another one.
type detailTab int

const (
	tabInfo detailTab = iota
	tabDetails
	tabComments
	tabAttachments
	tabLinks
	tabSubtasks
	tabChildren
	tabCount
)

var detailTabNames = [tabCount]string{
	tabInfo:        "Info",
	tabDetails:     "Details",
	tabComments:    "Comments",
	tabAttachments: "Attachments",
	tabLinks:       "Links",
	tabSubtasks:    "Subtasks",
	tabChildren:    "Children",
}

// childFields is what a row in the Children tab shows, and no more: the tab
// lists children the way the other related-item tabs list their items.
var childFields = []string{"summary", "status", "issuetype"}

// childLimit caps the children fetched for one epic. A page is what the tab
// can usefully show; an epic with more than this is read in the list pane.
const childLimit = 100

// tabBarRows is what the tab strip costs the body: the labels and the rule
// under them.
const tabBarRows = 2

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

type detailMsg struct {
	request uint64
	issue   *jira.Issue
	err     error
}

type commentsMsg struct {
	request  uint64
	comments []jira.Comment
	err      error
}

type childrenMsg struct {
	request  uint64
	children []jira.Issue
	err      error
}

type detailTickMsg struct{ request uint64 }

// detailPane owns everything specific to one live work-item fetch and its
// viewport. The root model only opens, cancels, moves, resizes, and renders it.
type detailPane struct {
	key             string
	open            bool
	loading         bool
	issue           *jira.Issue
	err             error
	commentsLoading bool
	comments        []jira.Comment
	commentsErr     error
	childrenLoading bool
	children        []jira.Issue
	childrenErr     error

	request uint64
	cancel  context.CancelFunc
	// ctx is the open fetch's context, kept so that a request started once the
	// item has arrived -- the children of an epic -- is cancelled with it.
	ctx context.Context
	// tab is the page on screen; tops remembers where each page was left, so
	// returning to a tab returns to the place in it, not to its top.
	tab   detailTab
	tops  [tabCount]int
	top   int
	width int
	rows  int
	lines []string
	frame int
	// items holds attachments. itemLines and selected track selectable entries
	// on the current attachment, comment, or related-item tab.
	items      []openable
	itemLines  []int
	selected   int
	selections [tabCount]int
	// hit is the line the last search jump landed on, -1 when there is none
	// the next jump can count from.
	hit int
	// rereading marks a fetch of the item already on screen. It keeps the
	// stale page visible while the read is out, and puts every tab back where
	// it was left once the read is in: a reload is not navigation.
	rereading bool
	keptTop   int
	keptTops  [tabCount]int
	// sprintField is the site's Sprint field. It is a custom field with an id
	// of its own on every site, so it is only known once the field metadata
	// has arrived; fieldsKnown says it has, or that it failed to. Until then
	// the item's own read is held, with issueHeld set, so that a session
	// pinned to an item at startup still asks for its sprint.
	sprintField string
	fieldsKnown bool
	issueHeld   bool
}

func (d *detailPane) fetch(client jira.Client, key string) []tea.Cmd {
	d.cancelFetch()
	d.key = key
	d.open, d.loading, d.err, d.issue, d.top, d.frame = true, true, nil, nil, 0, 0
	d.commentsLoading, d.comments, d.commentsErr = true, nil, nil
	d.childrenLoading, d.children, d.childrenErr = false, nil, nil
	d.tops = [tabCount]int{}
	d.selected = 0
	d.selections = [tabCount]int{}
	d.hit = -1
	d.rereading = false
	d.request++
	request := d.request
	ctx, cancel := context.WithCancel(context.Background())
	d.ctx, d.cancel = ctx, cancel
	comments := func() tea.Msg {
		comments, err := client.Comments(ctx, key)
		return commentsMsg{request: request, comments: comments, err: err}
	}
	d.issueHeld = !d.fieldsKnown
	if d.issueHeld {
		return []tea.Cmd{comments}
	}
	return []tea.Cmd{d.fetchIssue(client), comments}
}

// fetchIssue reads the open item itself: the fields every tab shows, and its
// sprint when the site has a Sprint field.
func (d *detailPane) fetchIssue(client jira.Client) tea.Cmd {
	request, key, ctx := d.request, d.key, d.ctx
	fields := append([]string(nil), detailFields...)
	if d.sprintField != "" {
		fields = append(fields, d.sprintField)
	}
	return func() tea.Msg {
		issue, err := client.Issue(ctx, key, fields)
		return detailMsg{request: request, issue: issue, err: err}
	}
}

// useFields takes the site's Sprint field once the field metadata is in, or
// the one already known when the metadata could not be fetched, and sends the
// item's read if it was held waiting for either.
func (d *detailPane) useFields(client jira.Client, sprintField string) tea.Cmd {
	d.sprintField, d.fieldsKnown = sprintField, true
	if !d.issueHeld {
		return nil
	}
	d.issueHeld = false
	if !d.loading || d.cancel == nil {
		return nil
	}
	return d.fetchIssue(client)
}

// reread fetches the open item again without leaving the place the user was
// reading it at.
func (d *detailPane) reread(client jira.Client) []tea.Cmd {
	issue, lines, top, tops, selected, selections := d.issue, d.lines, d.top, d.tops, d.selected, d.selections
	cmds := d.fetch(client, d.key)
	if issue != nil {
		d.selected = selected
		d.selections = selections
		d.issue, d.lines = issue, lines
		d.rereading, d.keptTop, d.keptTops = true, top, tops
		d.keptTops[d.tab] = top
	}
	return cmds
}

func (d *detailPane) tick() tea.Cmd {
	request := d.request
	return tea.Tick(80*time.Millisecond, func(time.Time) tea.Msg {
		return detailTickMsg{request: request}
	})
}

func (d *detailPane) handleTick(msg detailTickMsg) tea.Cmd {
	if (!d.loading && !d.commentsLoading && !d.childrenLoading) || msg.request != d.request {
		return nil
	}
	d.frame = (d.frame + 1) % len(spinnerFrames)
	if d.issue != nil && (d.commentsLoading || d.childrenLoading) {
		d.render()
	}
	return d.tick()
}

func (d *detailPane) cancelFetch() {
	if d.cancel != nil {
		d.cancel()
		d.cancel = nil
	}
}

func (d *detailPane) selectionMoved() {
	if !d.loading && !d.commentsLoading && !d.childrenLoading {
		return
	}
	d.cancelFetch()
	d.request++
	d.loading, d.commentsLoading, d.childrenLoading = false, false, false
	d.issueHeld = false
	d.rereading = false
	d.err = errors.New("detail fetch cancelled because the selection moved")
	d.comments, d.commentsErr = nil, nil
	d.children, d.childrenErr = nil, nil
	d.lines = nil
}

// handle takes the item itself. Whether the item is an epic is only known
// once it has arrived, so the fetch of its children starts here rather than
// alongside the other two requests.
func (d *detailPane) handle(client jira.Client, msg detailMsg) (bool, tea.Cmd) {
	if msg.request != d.request || !d.loading {
		return false, nil
	}
	d.loading = false
	if msg.err != nil {
		d.cancelFetch()
		d.commentsLoading = false
		d.issue = nil
		d.err = detailError(msg.err)
		d.lines = nil
		return true, nil
	}
	d.issue, d.err = msg.issue, nil
	cmd := d.fetchChildren(client)
	if cmd != nil {
		// The spinner's tick chain may have stopped while this request was in
		// flight, so the children fetch restarts it alongside itself.
		cmd = tea.Batch(cmd, d.tick())
	}
	d.normalizeTab()
	d.finishFetch()
	d.render()
	return true, cmd
}

// fetchChildren asks for the item's children when it is an epic, reusing the
// detail fetch's context so that moving off the item cancels this too.
func (d *detailPane) fetchChildren(client jira.Client) tea.Cmd {
	if !d.isEpic() || d.cancel == nil {
		return nil
	}
	d.childrenLoading = true
	request, key, ctx := d.request, d.issue.Key, d.ctx
	return func() tea.Msg {
		result, err := client.Search(ctx, jira.SearchOptions{
			JQL:        fmt.Sprintf("parent = %q ORDER BY created ASC", key),
			Fields:     childFields,
			MaxResults: childLimit,
		})
		if err != nil {
			return childrenMsg{request: request, err: err}
		}
		return childrenMsg{request: request, children: result.Issues}
	}
}

func (d *detailPane) handleChildren(msg childrenMsg) bool {
	if msg.request != d.request || !d.childrenLoading {
		return false
	}
	d.childrenLoading = false
	d.childrenErr = msg.err
	d.children = append(d.children[:0], msg.children...)
	d.finishFetch()
	d.render()
	return true
}

// isEpic reports whether the open item is the kind that has children rather
// than subtasks. Sites rename the type's display name in case only, so the
// comparison is case-insensitive.
func (d *detailPane) isEpic() bool {
	return d.issue != nil && strings.EqualFold(strings.TrimSpace(d.issue.Type), "Epic")
}

func (d *detailPane) handleComments(msg commentsMsg) bool {
	if msg.request != d.request || !d.commentsLoading {
		return false
	}
	d.commentsLoading = false
	d.commentsErr = msg.err
	d.comments = append(d.comments[:0], msg.comments...)
	d.finishFetch()
	d.render()
	return true
}

func (d *detailPane) finishFetch() {
	if !d.loading && !d.commentsLoading && !d.childrenLoading {
		d.cancelFetch()
		if d.rereading {
			d.rereading = false
			d.tops, d.top = d.keptTops, d.keptTops[d.tab]
		}
	}
}

func detailError(err error) error {
	switch {
	case jira.HasStatus(err, http.StatusNotFound):
		return errors.New("work item does not exist")
	case jira.HasStatus(err, http.StatusForbidden):
		return errors.New("work item exists, but you are not permitted to view it")
	default:
		return err
	}
}

func (d *detailPane) resize(width, rows int) {
	d.width, d.rows = max(width, 0), max(rows, 0)
	d.render()
}

func (d *detailPane) render() {
	if d.issue == nil || d.width <= 0 {
		d.lines = nil
		d.clamp()
		return
	}
	var lines []string
	switch d.tab {
	case tabDetails:
		lines = d.renderDetails()
	case tabComments:
		lines = d.renderComments()
	case tabAttachments:
		lines = d.renderAttachments()
	case tabLinks:
		d.prepareRelatedSelection()
		lines = d.renderLinks()
	case tabSubtasks:
		d.prepareRelatedSelection()
		lines = d.renderSubtasks()
	case tabChildren:
		d.prepareRelatedSelection()
		lines = d.renderChildren()
	default:
		lines = d.renderInfo()
	}
	for n := range lines {
		lines[n] = fitWidth(lines[n], d.width)
	}
	d.lines = lines
	d.clamp()
}

// renderInfo is the landing tab: the item's summary and its description, which
// is what the eye wants first and what the other tabs are read around.
func (d *detailPane) renderInfo() []string {
	lines := wrapDetailLine(summaryStyle.Render(d.issue.Summary), d.width)
	lines = append(lines, "", sectionHeader("Description", d.width), "")
	return append(lines, d.renderDescription()...)
}

func (d *detailPane) renderDescription() []string {
	i := d.issue
	switch {
	case i.Description.IsEmpty():
		return []string{"No description provided."}
	}
	rendered, err := adf.Render(i.Description, adf.Options{Width: d.width})
	switch {
	case err != nil:
		return []string{"Description could not be rendered: " + err.Error()}
	case len(rendered) == 0:
		return []string{"No description provided."}
	default:
		return rendered
	}
}

func (d *detailPane) renderDetails() []string {
	i := d.issue
	fields := [][2]string{
		{"Key", i.Key},
		{"Status", valueOr(i.Status.Name, "None")},
		{"Assignee", userName(i.Assignee, "Unassigned")},
		{"Reporter", userName(i.Reporter, "None")},
		{"Priority", priorityName(i.Priority)},
		{"Type", valueOr(i.Type, "None")},
		{"Parent", parentName(i.Parent)},
	}
	if d.sprintField != "" {
		if sprint := sprintName(i.Raw[d.sprintField]); sprint != "" {
			fields = append(fields, [2]string{"Sprint", sprint})
		}
	}
	fields = append(fields, [][2]string{
		{"Labels", labels(i.Labels)},
		{"Created", ticketTimestamp(i.Created)},
		{"Updated", ticketTimestamp(i.Updated)},
	}...)
	var lines []string
	for _, field := range fields {
		lines = append(lines, wrapDetailLine(fieldLabelStyle.Render(field[0]+":")+" "+field[1], d.width)...)
	}
	return lines
}

func (d *detailPane) renderComments() []string {
	d.itemLines = d.itemLines[:0]
	switch {
	case d.commentsLoading:
		return []string{spinnerFrames[d.frame] + " Loading comments…"}
	case d.commentsErr != nil:
		return []string{"Comments could not be loaded."}
	case len(d.comments) == 0:
		return []string{"No comments."}
	}
	d.selected = min(max(d.selected, 0), len(d.comments)-1)
	var lines []string
	for index, comment := range d.comments {
		if index > 0 {
			lines = append(lines, "", commentSeparator(d.width), "")
		}
		d.itemLines = append(d.itemLines, len(lines))
		rendered := renderComment(comment, max(d.width-2, 1))
		for n, line := range rendered {
			marker := "  "
			if n == 0 && index == d.selected {
				marker, line = "▸ ", selectedStyle.Render(ansi.Strip(line))
			}
			lines = append(lines, marker+line)
		}
	}
	return lines
}

func (d *detailPane) selectedComment() (jira.Comment, bool) {
	if d.tab != tabComments || d.issue == nil || d.loading || d.commentsLoading || d.commentsErr != nil || d.selected < 0 || d.selected >= len(d.comments) {
		return jira.Comment{}, false
	}
	comment := d.comments[d.selected]
	return comment, comment.ID != ""
}

// renderAttachments lists what can be opened from the item: its attachments,
// then the images its description embeds, each one selectable. The lines each
// entry starts on are kept so that moving the selection can scroll to it.
func (d *detailPane) renderAttachments() []string {
	d.items = d.openables()
	d.itemLines = d.itemLines[:0]
	d.selected = min(max(d.selected, 0), max(len(d.items)-1, 0))
	var lines []string
	if len(d.issue.Attachments) == 0 {
		lines = append(lines, "No attachments.")
	}
	embedded := false
	for index, item := range d.items {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		if item.embedded && !embedded {
			embedded = true
			lines = append(lines, sectionHeader("Embedded in description", d.width), "")
		}
		d.itemLines = append(d.itemLines, len(lines))
		marker, name := "  ", itemKeyStyle.Render(item.name)
		if index == d.selected {
			marker, name = "▸ ", selectedStyle.Render(item.name)
		}
		lines = append(lines, indentedLines(marker, name, d.width)...)
		lines = append(lines, indentedLines("  ", noteStyle.Render(item.meta), d.width)...)
	}
	return lines
}

// moveSelection moves through attachments, comments, and related work items,
// reporting false for a motion that is not one of the selecting ones, which
// then scrolls the page as it does on every other tab.
func (d *detailPane) moveSelection(action config.Action, count int) bool {
	if len(d.itemLines) == 0 || (d.tab != tabAttachments && d.tab != tabComments && !d.relatedTab()) {
		return false
	}
	n, last := max(count, 1), len(d.itemLines)-1
	switch action {
	case config.ActionDown:
		d.selected += n
	case config.ActionUp:
		d.selected -= n
	case config.ActionTop:
		d.selected = max(count-1, 0)
	case config.ActionBottom:
		d.selected = last
		if count > 0 {
			d.selected = count - 1
		}
	default:
		return false
	}
	d.selected = min(max(d.selected, 0), last)
	d.render()
	start, end := d.itemLines[d.selected], len(d.lines)
	if d.selected < last {
		end = d.itemLines[d.selected+1]
	}
	if end > d.top+d.bodyRows() {
		d.top = end - d.bodyRows()
	}
	if start < d.top {
		d.top = start
	}
	d.clamp()
	return true
}

// selectedItem is the entry Enter opens, when the Attachments tab is the page
// on screen and it has one.
func (d *detailPane) selectedItem() (openable, bool) {
	if d.issue == nil || d.tab != tabAttachments || d.selected >= len(d.items) {
		return openable{}, false
	}
	return d.items[d.selected], true
}

func (d *detailPane) renderLinks() []string {
	if len(d.issue.Links) == 0 {
		return []string{"No links."}
	}
	var lines []string
	for index, link := range d.issue.Links {
		if index > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, wrapDetailLine(noteStyle.Render(link.Relation), d.width)...)
		d.itemLines = append(d.itemLines, len(lines))
		lines = append(lines, d.selectableRelatedItem(index, link.Key, link.Summary, link.Status, link.Type)...)
	}
	return lines
}

func (d *detailPane) renderSubtasks() []string {
	if len(d.issue.Subtasks) == 0 {
		return []string{"No subtasks."}
	}
	var lines []string
	for index, subtask := range d.issue.Subtasks {
		if index > 0 {
			lines = append(lines, "")
		}
		d.itemLines = append(d.itemLines, len(lines))
		lines = append(lines, d.selectableRelatedItem(index, subtask.Key, subtask.Summary, subtask.Status, subtask.Type)...)
	}
	return lines
}

// renderChildren is the Children tab, shown only for epics: the items that
// name this one as their parent, in the same form the other related tabs use.
func (d *detailPane) renderChildren() []string {
	switch {
	case d.childrenLoading:
		return []string{spinnerFrames[d.frame] + " Loading children…"}
	case d.childrenErr != nil:
		return []string{"Children could not be loaded."}
	case len(d.children) == 0:
		return []string{"No children."}
	}
	var lines []string
	for index, child := range d.children {
		if index > 0 {
			lines = append(lines, "")
		}
		d.itemLines = append(d.itemLines, len(lines))
		lines = append(lines, d.selectableRelatedItem(index, child.Key, child.Summary, child.Status, child.Type)...)
	}
	return lines
}

func (d *detailPane) relatedTab() bool {
	return d.tab == tabLinks || d.tab == tabSubtasks || d.tab == tabChildren
}

func (d *detailPane) relatedKeys() []string {
	if d.issue == nil || (d.loading && !d.rereading) {
		return nil
	}
	var keys []string
	switch d.tab {
	case tabLinks:
		for _, link := range d.issue.Links {
			keys = append(keys, link.Key)
		}
	case tabSubtasks:
		for _, subtask := range d.issue.Subtasks {
			keys = append(keys, subtask.Key)
		}
	case tabChildren:
		if d.childrenLoading || d.childrenErr != nil {
			return nil
		}
		for _, child := range d.children {
			keys = append(keys, child.Key)
		}
	}
	return keys
}

func (d *detailPane) selectedRelatedKey() string {
	if d.loading {
		return ""
	}
	keys := d.relatedKeys()
	if d.selected < 0 || d.selected >= len(keys) {
		return ""
	}
	return keys[d.selected]
}

func (d *detailPane) prepareRelatedSelection() {
	d.itemLines = d.itemLines[:0]
	d.selected = min(max(d.selected, 0), max(len(d.relatedKeys())-1, 0))
}

func (d *detailPane) selectableRelatedItem(index int, key, summary string, status jira.Status, kind string) []string {
	marker, name := "  ", keyStyle.Render(key)
	if index == d.selected {
		marker, name = "▸ ", selectedStyle.Render(key)
	}
	lines := indentedLines(marker, name+" "+summary, d.width)
	meta := stateStyle.Render(valueOr(status.Name, "None")) + " · " + kindStyle.Render(valueOr(kind, "None"))
	return append(lines, indentedLines("  ", meta, d.width)...)
}

// sprintName is the sprint an item is in, from the Sprint field's value: a
// list of every sprint the item has been in, closed ones included. The one
// that is not closed is the sprint it is in now; an item that is in none of
// those was last in the latest closed one, which is named as closed. A sprint
// still to start is named as future. It is empty when the item has never been
// in a sprint.
func sprintName(value any) string {
	sprints, _ := value.([]any)
	var current, closed map[string]any
	for _, entry := range sprints {
		sprint, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := sprint["name"].(string); strings.TrimSpace(name) == "" {
			continue
		}
		if state, _ := sprint["state"].(string); strings.EqualFold(state, "closed") {
			closed = sprint
		} else {
			current = sprint
		}
	}
	if current == nil {
		current = closed
	}
	if current == nil {
		return ""
	}
	name, _ := current["name"].(string)
	state, _ := current["state"].(string)
	if state == "" || strings.EqualFold(state, "active") {
		return name
	}
	return name + " " + noteStyle.Render("("+strings.ToLower(state)+")")
}

// relatedItem is how another work item is written wherever one is referred to:
// its key, its summary, and the state and kind it is in, coloured the way the
// list colours the same values.
// parentName shows the parent's key beside its summary, as the related tabs do.
func parentName(parent *jira.Subtask) string {
	if parent == nil {
		return "None"
	}
	return keyStyle.Render(parent.Key) + " " + parent.Summary
}

func relatedItem(key, summary string, status jira.Status, kind string, width int) []string {
	lines := wrapDetailLine(keyStyle.Render(key)+" "+summary, width)
	meta := stateStyle.Render(valueOr(status.Name, "None")) + " · " + kindStyle.Render(valueOr(kind, "None"))
	return append(lines, wrapDetailLine(meta, width)...)
}

func attachmentSize(size int64) string {
	units := []struct {
		limit int64
		name  string
	}{{1 << 30, "GB"}, {1 << 20, "MB"}, {1 << 10, "kB"}}
	for _, unit := range units {
		if size >= unit.limit {
			return fmt.Sprintf("%.1f %s", float64(size)/float64(unit.limit), unit.name)
		}
	}
	return fmt.Sprintf("%d B", size)
}

// commentSeparator is the rule that keeps one comment from reading as the
// continuation of the one above it.
func commentSeparator(width int) string {
	if width <= 0 {
		return ""
	}
	return commentSeparatorStyle.Render(strings.Repeat("─", width))
}

func renderComment(comment jira.Comment, width int) []string {
	lines := wrapDetailLine(commentAuthorStyle.Render(userName(comment.Author, "Unknown author"))+" · "+ticketTimestamp(comment.Created), width)
	if comment.Updated.Sub(comment.Created) >= time.Second {
		lines = append(lines, wrapDetailLine("Edited: "+ticketTimestamp(comment.Updated), width)...)
	}
	switch {
	case comment.Body.IsEmpty():
		lines = append(lines, "No comment body.")
	default:
		rendered, err := adf.Render(comment.Body, adf.Options{Width: width})
		if err != nil {
			lines = append(lines, "Comment could not be rendered: "+err.Error())
		} else if len(rendered) == 0 {
			lines = append(lines, "No comment body.")
		} else {
			lines = append(lines, rendered...)
		}
	}
	return lines
}

// tabs is the strip as it stands for the open item: every tab, less the ones
// that do not apply to it. Children is an epic's tab, and an epic is the only
// kind of item that has any.
func (d *detailPane) tabs() []detailTab {
	tabs := make([]detailTab, 0, tabCount)
	for tab := detailTab(0); tab < tabCount; tab++ {
		if tab == tabChildren && !d.isEpic() {
			continue
		}
		tabs = append(tabs, tab)
	}
	return tabs
}

// normalizeTab falls back to the landing tab when the page on screen is one
// the open item does not have, which is what happens when an epic's Children
// tab is left open and the next item read is not an epic.
func (d *detailPane) normalizeTab() {
	if indexOfTab(d.tabs(), d.tab) < 0 {
		d.tab, d.top = tabInfo, d.tops[tabInfo]
	}
}

// tabIndex is where a tab sits in the visible strip, and -1 when it is not in
// it at all.
func indexOfTab(tabs []detailTab, tab detailTab) int {
	for index, candidate := range tabs {
		if candidate == tab {
			return index
		}
	}
	return -1
}

// setTab moves to a page of the pane, parking the current page's scroll
// position so that coming back lands where the eye left off.
func (d *detailPane) setTab(tab detailTab) {
	if tab < 0 || tab >= tabCount || tab == d.tab || indexOfTab(d.tabs(), tab) < 0 {
		return
	}
	d.tops[d.tab] = d.top
	d.selections[d.tab] = d.selected
	d.tab = tab
	d.selected = d.selections[tab]
	d.top = d.tops[tab]
	d.hit = -1
	d.render()
}

// cycleTab moves through the tab strip and wraps at either end.
func (d *detailPane) cycleTab(delta int) {
	tabs := d.tabs()
	index := indexOfTab(tabs, d.tab)
	if index < 0 {
		d.setTab(tabs[0])
		return
	}
	d.setTab(tabs[((index+delta)%len(tabs)+len(tabs))%len(tabs)])
}

func (d *detailPane) move(action config.Action, count int) {
	if d.moveSelection(action, count) {
		return
	}
	n := max(count, 1)
	half := max(d.bodyRows()/2, 1)
	switch action {
	case config.ActionDown:
		d.top += n
	case config.ActionUp:
		d.top -= n
	case config.ActionTop:
		d.top = max(count-1, 0)
	case config.ActionBottom:
		d.top = len(d.lines) - d.bodyRows()
		if count > 0 {
			d.top = count - 1
		}
	case config.ActionHalfPageDown:
		d.top += n * half
	case config.ActionHalfPageUp:
		d.top -= n * half
	case config.ActionViewportTop:
		d.top += n - 1
	case config.ActionViewportMid:
		d.top += half
	case config.ActionViewportBot:
		d.top += max(d.bodyRows()-n, 0)
	}
	d.clamp()
	if d.hit < d.top || d.hit >= d.top+d.bodyRows() {
		// Scrolled away from the last hit: the next n counts from what is on
		// screen, not from somewhere the user has left.
		d.hit = -1
	}
}

// bodyRows is what is left for content once the tab strip has taken its two
// rows.
func (d *detailPane) bodyRows() int { return max(d.rows-tabBarRows, 0) }

func (d *detailPane) clamp() {
	d.top = min(max(d.top, 0), max(len(d.lines)-d.bodyRows(), 0))
	if d.hit >= len(d.lines) {
		d.hit = -1
	}
}

func (d *detailPane) view(pattern string) []string {
	var lines []string
	switch {
	case d.loading && !d.rereading:
		lines = []string{spinnerFrames[d.frame] + " Loading…"}
	case d.err != nil:
		lines = []string{"Detail could not be loaded.", d.err.Error()}
	case len(d.lines) > 0:
		end := min(d.top+d.bodyRows(), len(d.lines))
		for i, line := range d.lines[d.top:end] {
			if pattern != "" && lineMatches(line, pattern) {
				style := matchStyle
				if d.top+i == d.hit {
					// The line n landed on stands out from the other matches,
					// as vim's CurSearch does, so the eye knows where it is.
					style = currentMatchStyle
				}
				// The line's own colours give way to the match marking: the
				// styling is interleaved with the text, and a match must not be
				// sliced out of the middle of an escape sequence.
				line = highlight(ansi.Strip(line), pattern, plainStyle, style)
			}
			lines = append(lines, line)
		}
	default:
		lines = []string{"No detail loaded."}
	}
	if d.issue == nil {
		return lines
	}
	return append(d.tabBar(), lines...)
}

// tabBar draws the strip jiratui puts above a work item: the tab names in a
// row, the active one reversed out of the accent colour, over a rule that runs
// the width of the pane and brightens under the active tab. It is what says
// which page of the item is on screen without spending a line on a title.
//
// A pane too narrow for every name shows a window of them around the active
// tab, marked with chevrons at whichever end is cut, because a strip of
// ellipses says nothing about where the user is.
func (d *detailPane) tabBar() []string {
	const gap = 2
	tabs := d.tabs()
	first, last := d.visibleTabs(tabs, gap)

	var labels, rule strings.Builder
	write := func(text string, active bool) {
		if active {
			labels.WriteString(activeTabStyle.Render(text))
			rule.WriteString(activeTabRuleStyle.Render(strings.Repeat("─", ansi.StringWidth(text))))
			return
		}
		labels.WriteString(inactiveTabStyle.Render(text))
		rule.WriteString(inactiveTabRuleStyle.Render(strings.Repeat("─", ansi.StringWidth(text))))
	}
	if first > 0 {
		write("‹ ", false)
	}
	for index := first; index <= last; index++ {
		if index > first {
			write(strings.Repeat(" ", gap), false)
		}
		write(detailTabNames[tabs[index]], tabs[index] == d.tab)
	}
	if last < len(tabs)-1 {
		write(" ›", false)
	}
	if pad := d.width - ansi.StringWidth(ansi.Strip(rule.String())); pad > 0 {
		rule.WriteString(inactiveTabRuleStyle.Render(strings.Repeat("─", pad)))
	}
	return []string{fitWidth(labels.String(), d.width), fitWidth(rule.String(), d.width)}
}

// visibleTabs is the run of tabs that fits the pane, grown outwards from the
// active one so that it is always on screen and its neighbours are shown in
// preference to distant tabs.
func (d *detailPane) visibleTabs(tabs []detailTab, gap int) (int, int) {
	active := max(indexOfTab(tabs, d.tab), 0)
	first, last := active, active
	width := ansi.StringWidth(detailTabNames[tabs[active]]) + 4 // room for both chevrons
	for {
		grew := false
		if last < len(tabs)-1 && width+gap+ansi.StringWidth(detailTabNames[tabs[last+1]]) <= d.width {
			last++
			width += gap + ansi.StringWidth(detailTabNames[tabs[last]])
			grew = true
		}
		if first > 0 && width+gap+ansi.StringWidth(detailTabNames[tabs[first-1]]) <= d.width {
			first--
			width += gap + ansi.StringWidth(detailTabNames[tabs[first]])
			grew = true
		}
		if !grew {
			return first, last
		}
	}
}

func (d *detailPane) close() {
	d.cancelFetch()
	request, tab := d.request+1, d.tab
	// The Sprint field belongs to the site rather than to the item, so it
	// outlives the item it was learned while reading.
	*d = detailPane{request: request, tab: tab, hit: -1, sprintField: d.sprintField, fieldsKnown: d.fieldsKnown}
}

func fitWidth(s string, width int) string {
	if width <= 0 {
		return ""
	}
	return ansi.Truncate(s, width, "…")
}

func wrapDetailLine(s string, width int) []string {
	if width <= 0 {
		return nil
	}
	return strings.Split(ansi.Hardwrap(ansi.Wordwrap(s, width, ""), width, false), "\n")
}

// indentedLines wraps s beside a two-column gutter: the first line carries
// marker, and the lines it wraps onto are indented to match.
func indentedLines(marker, s string, width int) []string {
	lines := wrapDetailLine(s, max(width-2, 1))
	for n := range lines {
		if n == 0 {
			lines[n] = marker + lines[n]
		} else {
			lines[n] = "  " + lines[n]
		}
	}
	return lines
}

func valueOr(value, absent string) string {
	if strings.TrimSpace(value) == "" {
		return absent
	}
	return value
}

func priorityName(p *jira.Priority) string {
	if p == nil {
		return "None"
	}
	return valueOr(p.Name, "None")
}

func labels(values []string) string {
	if len(values) == 0 {
		return "None"
	}
	return strings.Join(values, ", ")
}

func attachmentTimestamp(t time.Time) string {
	return formatTimestamp(t, "2006-01-02 15:04 MST")
}

func ticketTimestamp(t time.Time) string {
	return formatTimestamp(t, "Jan 2, 2006 15:04 MST")
}

func formatTimestamp(t time.Time, layout string) string {
	if t.IsZero() {
		return "Unknown"
	}
	return t.Format(layout)
}

// sectionHeader marks a section of the detail pane the way jiratui marks one:
// an accented title over a rule that runs the width of the pane.
func sectionHeader(title string, width int) string {
	if width <= 0 {
		return ""
	}
	return sectionStyle.Render(title)
}
