// Package task implements lists of tasks as Microsoft To Do has them: lists,
// groups of lists, tasks with steps, My Day and reminders, and lists shared
// with people on this and other Domains (ADR 25, RFC 16).
//
// A list is stored the way a meeting is (ADR 22). g_task_list says who owns
// it; every change the owner makes, a rename, a member added or removed, the
// list deleted, is a new row in g_task_list_revision with its members. A task
// is stored the way an answer is: g_task says what it is and which list it is
// in, and every change any member makes is a new row in g_task_revision with
// the whole task. Nothing canonical is updated or deleted. A task is shown as
// its winning revision, the latest by changed_at and then revision_id, and is
// deleted once any revision is (RFC 16.4), so that every Domain holding the
// same revisions shows the same task whatever order they arrived in.
//
// What is a customer's own is a projection and never crosses Domains (RFC
// 16.7): task_list holds a mailbox's copy of a list with its group, position,
// theme and sorting, task_group the customer's groups, and task the My Day
// and reminder of one task. task_change records every change a customer
// should see, whoever made it, and is the feed clients sync by.
//
// Lists and tasks cross Domains as RFC 16 describes: the owner's Domain sends
// every list revision to the Domains of the members, and the Domain of the
// member who changed a task sends it to every other member's Domain
// (federate.go, receive.go). Without federation every address is on this
// Server and sharing is local.
package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/103mail/webmail-server/internal/federation"
	"github.com/103mail/webmail-server/internal/store"
)

// Service implements the tasks domain.
type Service struct {
	db *store.DB
	// fed is nil on a Server without federation, where every address is
	// local and no list leaves it.
	fed Federator
	// notices writes the owner's mailer-daemon messages; nil drops them.
	notices Noticer
	// pageSize is how many change rows one read of the feed covers.
	pageSize int
}

// New returns a Service.
func New(db *store.DB) *Service { return &Service{db: db, pageSize: defaultPageSize} }

// defaultPageSize bounds one answer of the change feed. It is ours, not the
// RFC's.
const defaultPageSize = 500

// Noticer writes a local message from mailer-daemon into someone's inbox. It
// is satisfied by *email.Service and never sends anything off this Server
// (RFC 16.1, 16.5).
type Noticer interface {
	Notice(ctx context.Context, originDomain, recipient, subject, body string) error
}

// NotifyBy supplies the mail domain that tells owners who their lists did
// not reach.
func (s *Service) NotifyBy(n Noticer) { s.notices = n }

// ErrNotOwner refuses a change only the owner of a list can make: renaming
// it, sharing it or removing someone from it (RFC 16.5, 16.8).
var ErrNotOwner = errors.New("only the owner can change the list")

// ErrBadInput is a change that cannot be made as asked, such as an empty
// title or a repeat without a due date.
var ErrBadInput = errors.New("invalid task data")

func badInput(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBadInput, fmt.Sprintf(format, args...))
}

// Statuses of a list and a task.
const (
	statusActive  = federation.TaskStatusActive
	statusDeleted = federation.TaskStatusDeleted
)

// Entities of the change feed.
const (
	entityList  = "list"
	entityTask  = "task"
	entityGroup = "group"
)

// Member is an address a list is shared with.
type Member struct {
	Email string `json:"email"`
	Name  string `json:"name"`
}

// TaskList is a list as one mailbox holds it, with the customer's own
// settings for it.
type TaskList struct {
	ListID        int64    `json:"listId"`
	MailboxID     int64    `json:"mailboxId"`
	FederationID  string   `json:"federationId"`
	Name          string   `json:"name"`
	OwnerEmail    string   `json:"ownerEmail"`
	OwnerName     string   `json:"ownerName"`
	IsOwner       bool     `json:"isOwner"`
	IsShared      bool     `json:"isShared"`
	IsDefault     bool     `json:"isDefault"`
	Members       []Member `json:"members"`
	Revision      int      `json:"revision"`
	GroupID       int64    `json:"groupId"`
	Position      float64  `json:"position"`
	Theme         int      `json:"theme"`
	SortBy        string   `json:"sortBy"`
	SortReverse   bool     `json:"sortReverse"`
	HideCompleted bool     `json:"hideCompleted"`
	CreatedAt     string   `json:"createdAt"`
	Deleted       bool     `json:"deleted,omitempty"`
}

// Group is one of a customer's groups of lists.
type Group struct {
	GroupID   int64   `json:"groupId"`
	Name      string  `json:"name"`
	Position  float64 `json:"position"`
	Collapsed bool    `json:"collapsed"`
	Deleted   bool    `json:"deleted,omitempty"`
}

// Repeat is how a task repeats, as RFC 16.3 has it.
type Repeat = federation.TaskRepeat

// Step is one step of a task.
type Step struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	IsDone bool   `json:"isDone"`
}

// Task is a task as one customer sees it: its winning revision, and their
// own My Day and reminder.
type Task struct {
	TaskID       int64   `json:"taskId"`
	ListID       int64   `json:"listId"`
	FederationID string  `json:"federationId"`
	Title        string  `json:"title"`
	Note         string  `json:"note"`
	IsImportant  bool    `json:"isImportant"`
	IsDone       bool    `json:"isDone"`
	DoneAt       *string `json:"doneAt"`
	DueDate      *string `json:"dueDate"`
	Repeat       *Repeat `json:"repeat"`
	Steps        []Step  `json:"steps"`
	// Categories are the task's category names, [] for none (RFC 16.3).
	Categories []string `json:"categories"`
	// Assignee is the member the task is assigned to, or nil. Someone no
	// longer in the list is shown as nobody.
	Assignee   *string `json:"assignee"`
	Position   float64 `json:"position"`
	MyDay      *string `json:"myDay"`
	MyDayAt    *string `json:"myDayAt"`
	RemindAt   *string `json:"remindAt"`
	RemindedAt *string `json:"remindedAt"`
	CreatedAt  string  `json:"createdAt"`
	CreatedBy  string  `json:"createdBy"`
	ChangedAt  string  `json:"changedAt"`
	ChangedBy  string  `json:"changedBy"`
	Deleted    bool    `json:"deleted,omitempty"`
}

// Changes is what changed for a customer since a cursor.
type Changes struct {
	Cursor int64      `json:"cursor"`
	More   bool       `json:"more"`
	Lists  []TaskList `json:"lists"`
	Groups []Group    `json:"groups"`
	Tasks  []Task     `json:"tasks"`
}

// rfc3339 formats a timestamp the way the rest of the API does, with an
// explicit +00:00 offset.
func rfc3339(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05-07:00") }

func rfc3339Ptr(t sql.NullTime) *string {
	if !t.Valid {
		return nil
	}
	v := rfc3339(t.Time)
	return &v
}

// listRow is a g_task_list: the list's identity and owner.
type listRow struct {
	id        int64
	fedID     string
	owner     string
	ownerName string
	createdAt time.Time
}

// listRevision is one g_task_list_revision with its members.
type listRevision struct {
	id        int64
	number    int
	status    string
	name      string
	changedAt time.Time
	members   []string
}

func loadList(ctx context.Context, q store.Queryer, gListID int64) (*listRow, error) {
	l := listRow{id: gListID}
	err := q.QueryRowContext(ctx,
		`SELECT "federation_id", "owner_email", "owner_name", "created_at" FROM "g_task_list" WHERE "id" = ? LIMIT 1`,
		gListID).Scan(&l.fedID, &l.owner, &l.ownerName, &l.createdAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look up list: %w", err)
	}
	return &l, nil
}

func listByFedID(ctx context.Context, q store.Queryer, fedID string) (*listRow, error) {
	id, err := store.SelectInt(ctx, q, `SELECT "id" FROM "g_task_list" WHERE "federation_id" = ? LIMIT 1`, fedID)
	if err != nil {
		return nil, fmt.Errorf("look up list: %w", err)
	}
	if id == 0 {
		return nil, nil
	}
	return loadList(ctx, q, id)
}

// latestRevision is the highest revision held of a list, nil for none.
func latestRevision(ctx context.Context, q store.Queryer, gListID int64) (*listRevision, error) {
	return revisionWhere(ctx, q, `"g_task_list_id" = ? ORDER BY "revision" DESC`, gListID)
}

func revisionWhere(ctx context.Context, q store.Queryer, where string, args ...any) (*listRevision, error) {
	var r listRevision
	err := q.QueryRowContext(ctx,
		`SELECT "id", "revision", "status", "name", "changed_at" FROM "g_task_list_revision" WHERE `+where+` LIMIT 1`,
		args...).Scan(&r.id, &r.number, &r.status, &r.name, &r.changedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look up list revision: %w", err)
	}
	if r.members, err = store.SelectStrings(ctx, q,
		`SELECT "email" FROM "g_task_list_member" WHERE "g_task_list_revision_id" = ? ORDER BY "id"`, r.id); err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	return &r, nil
}

// wasMember reports whether any revision held of a list named an address.
func wasMember(ctx context.Context, q store.Queryer, gListID int64, address string) (bool, error) {
	n, err := store.SelectInt(ctx, q,
		`SELECT COUNT(*) FROM "g_task_list_member" JOIN "g_task_list_revision" `+
			`ON "g_task_list_revision"."id" = "g_task_list_member"."g_task_list_revision_id" `+
			`WHERE "g_task_list_revision"."g_task_list_id" = ? AND "g_task_list_member"."email" = ?`, gListID, address)
	if err != nil {
		return false, fmt.Errorf("look up former member: %w", err)
	}
	return n > 0, nil
}

// projection is one task_list row: a mailbox's copy of a list.
type projection struct {
	id, customerID, mailboxID, gListID int64
	groupID                            sql.NullInt64
	position                           float64
	theme                              int
	sortBy                             string
	sortReverse, hideCompleted         bool
	createdAt                          time.Time
	deletedAt                          sql.NullTime
}

const projectionColumns = `"id", "customer_id", "mailbox_id", "g_task_list_id", "task_group_id", "position", "theme", ` +
	`"sort_by", "sort_reverse", "hide_completed", "created_at", "deleted_at"`

func scanProjection(row interface{ Scan(...any) error }) (*projection, error) {
	var p projection
	if err := row.Scan(&p.id, &p.customerID, &p.mailboxID, &p.gListID, &p.groupID, &p.position, &p.theme,
		&p.sortBy, &p.sortReverse, &p.hideCompleted, &p.createdAt, &p.deletedAt); err != nil {
		return nil, err
	}
	return &p, nil
}

func projectionsWhere(ctx context.Context, q store.Queryer, where string, args ...any) ([]*projection, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+projectionColumns+` FROM "task_list" WHERE `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("list task lists: %w", err)
	}
	defer rows.Close()
	var out []*projection
	for rows.Next() {
		p, err := scanProjection(rows)
		if err != nil {
			return nil, fmt.Errorf("scan task list: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// holding is a list as a customer holds it, ready to read or change.
type holding struct {
	p       *projection
	l       *listRow
	latest  *listRevision
	aliases []string
}

// hold reads a customer's list by its listId. A list they do not hold, or
// no longer hold, is nil.
func (s *Service) hold(ctx context.Context, q store.Queryer, customerID, listID int64) (*holding, error) {
	ps, err := projectionsWhere(ctx, q, `"customer_id" = ? AND "id" = ? AND "deleted_at" IS NULL`, customerID, listID)
	if err != nil || len(ps) == 0 {
		return nil, err
	}
	return s.holdingOf(ctx, q, ps[0])
}

func (s *Service) holdingOf(ctx context.Context, q store.Queryer, p *projection) (*holding, error) {
	h := &holding{p: p}
	var err error
	if h.l, err = loadList(ctx, q, p.gListID); err != nil || h.l == nil {
		return nil, err
	}
	if h.latest, err = latestRevision(ctx, q, p.gListID); err != nil || h.latest == nil {
		return nil, err
	}
	if h.aliases, err = aliasesOf(ctx, q, p.mailboxID); err != nil {
		return nil, err
	}
	return h, nil
}

// isOwner reports whether the holder owns the list, on a Domain of this
// Server, which is where its owner's changes are made.
func (s *Service) isOwner(h *holding) bool {
	return contains(h.aliases, h.l.owner) && !s.remote(h.l.owner)
}

// self is the holder's address in the list: the alias of their mailbox the
// list names, or the mailbox's first address.
func (h *holding) self() string {
	for _, a := range h.aliases {
		if contains(h.latest.members, a) {
			return a
		}
	}
	if len(h.aliases) > 0 {
		return h.aliases[0]
	}
	return ""
}

func aliasesOf(ctx context.Context, q store.Queryer, mailboxID int64) ([]string, error) {
	var defaultFirst []string
	def, err := store.SelectString(ctx, q,
		`SELECT "alias"."email" FROM "mailbox" JOIN "alias" ON "alias"."id" = "mailbox"."default_alias_id" `+
			`WHERE "mailbox"."id" = ? LIMIT 1`, mailboxID)
	if err != nil {
		return nil, fmt.Errorf("look up default alias: %w", err)
	}
	if def != "" {
		defaultFirst = append(defaultFirst, strings.ToLower(def))
	}
	all, err := store.SelectStrings(ctx, q, `SELECT "email" FROM "alias" WHERE "mailbox_id" = ? ORDER BY "id"`, mailboxID)
	if err != nil {
		return nil, fmt.Errorf("list aliases: %w", err)
	}
	for _, a := range all {
		if a = strings.ToLower(a); !contains(defaultFirst, a) {
			defaultFirst = append(defaultFirst, a)
		}
	}
	return defaultFirst, nil
}

// renderList is a holding as the API shows it.
func (s *Service) renderList(ctx context.Context, q store.Queryer, h *holding) (TaskList, error) {
	out := TaskList{
		ListID:        h.p.id,
		MailboxID:     h.p.mailboxID,
		FederationID:  h.l.fedID,
		Name:          h.latest.name,
		OwnerEmail:    h.l.owner,
		OwnerName:     h.l.ownerName,
		IsOwner:       s.isOwner(h),
		IsShared:      len(h.latest.members) > 1,
		Revision:      h.latest.number,
		GroupID:       h.p.groupID.Int64,
		Position:      h.p.position,
		Theme:         h.p.theme,
		SortBy:        h.p.sortBy,
		SortReverse:   h.p.sortReverse,
		HideCompleted: h.p.hideCompleted,
		CreatedAt:     rfc3339(h.p.createdAt),
		Members:       []Member{},
	}
	def, err := store.SelectInt(ctx, q, `SELECT COALESCE("default_task_list_id", 0) FROM "customer" WHERE "id" = ?`,
		h.p.customerID)
	if err != nil {
		return out, fmt.Errorf("look up the default list: %w", err)
	}
	out.IsDefault = def == h.p.id
	names, err := namesOf(ctx, q, h.latest.members)
	if err != nil {
		return out, err
	}
	for _, m := range h.latest.members {
		name := names[m]
		if name == "" && m == h.l.owner {
			name = h.l.ownerName
		}
		out.Members = append(out.Members, Member{Email: m, Name: name})
	}
	return out, nil
}

// namesOf are the display names of the addresses this Server knows.
func namesOf(ctx context.Context, q store.Queryer, addresses []string) (map[string]string, error) {
	out := map[string]string{}
	if len(addresses) == 0 {
		return out, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT "email", "name" FROM "alias" WHERE "email" IN (`+
		store.Placeholders(len(addresses))+`)`, stringArgs(addresses)...)
	if err != nil {
		return nil, fmt.Errorf("look up member names: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var email string
		var name sql.NullString
		if err := rows.Scan(&email, &name); err != nil {
			return nil, fmt.Errorf("scan member name: %w", err)
		}
		out[strings.ToLower(email)] = name.String
	}
	return out, rows.Err()
}

// ListLists returns every list the customer's mailboxes hold, not deleted
// or left.
func (s *Service) ListLists(ctx context.Context, customerID int64) ([]TaskList, error) {
	if err := s.ensureDefault(ctx, customerID); err != nil {
		return nil, err
	}
	ps, err := projectionsWhere(ctx, s.db, `"customer_id" = ? AND "deleted_at" IS NULL ORDER BY "position", "id"`, customerID)
	if err != nil {
		return nil, err
	}
	out := []TaskList{}
	for _, p := range ps {
		h, err := s.holdingOf(ctx, s.db, p)
		if err != nil {
			return nil, err
		}
		if h == nil {
			continue
		}
		l, err := s.renderList(ctx, s.db, h)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, nil
}

// taskRow is a g_task.
type taskRow struct {
	id        int64
	fedID     string
	gListID   int64
	createdBy string
	createdAt time.Time
}

// revision is one g_task_revision: the whole task at one change.
type revision struct {
	id         int64
	gTaskID    int64
	revisionID string
	status     string
	title      string
	note       string
	important  bool
	done       bool
	doneAt     sql.NullTime
	due        *string
	repeat     *Repeat
	steps      []federation.TaskStep
	categories []string
	assignee   string // lowercase, empty for nobody
	position   float64
	changedAt  string
	changedBy  string
}

// beats reports whether r wins over o by RFC 16.4: the later changed_at, and
// for the same changed_at the higher revision_id. Both are compared as the
// lowercase strings they are stored as, which is time order for changed_at.
func (r *revision) beats(o *revision) bool {
	if r.changedAt != o.changedAt {
		return r.changedAt > o.changedAt
	}
	return r.revisionID > o.revisionID
}

// state is a task as every revision held of it decides: the winner, and
// whether any revision deleted it.
type state struct {
	task    taskRow
	win     *revision
	deleted bool
}

func (st *state) add(r *revision) {
	if r.status == statusDeleted {
		st.deleted = true
	}
	if st.win == nil || r.beats(st.win) {
		st.win = r
	}
}

const stateColumns = `"g_task"."id", "g_task"."federation_id", "g_task"."g_task_list_id", "g_task"."created_by", ` +
	`"g_task"."created_at", "g_task_revision"."id", "g_task_revision"."revision_id", "g_task_revision"."status", ` +
	`"g_task_revision"."title", "g_task_revision"."notes", "g_task_revision"."is_important", ` +
	`"g_task_revision"."is_done", "g_task_revision"."done_at", "g_task_revision"."due_date", ` +
	`"g_task_revision"."repeat", "g_task_revision"."steps", "g_task_revision"."categories", ` +
	`"g_task_revision"."assignee", "g_task_revision"."position", ` +
	`"g_task_revision"."changed_at", "g_task_revision"."changed_by"`

// statesWhere reads the tasks a condition on g_task picks, each decided by
// all its revisions, in the order of their ids.
func statesWhere(ctx context.Context, q store.Queryer, where string, args ...any) ([]*state, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+stateColumns+` FROM "g_task" JOIN "g_task_revision" `+
		`ON "g_task_revision"."g_task_id" = "g_task"."id" WHERE `+where+` ORDER BY "g_task"."id"`, args...)
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	defer rows.Close()
	var out []*state
	for rows.Next() {
		var t taskRow
		var r revision
		var due, repeat, assignee sql.NullString
		var steps, categories string
		if err := rows.Scan(&t.id, &t.fedID, &t.gListID, &t.createdBy, &t.createdAt, &r.id, &r.revisionID,
			&r.status, &r.title, &r.note, &r.important, &r.done, &r.doneAt, &due, &repeat, &steps, &categories,
			&assignee, &r.position, &r.changedAt, &r.changedBy); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		r.gTaskID = t.id
		if due.Valid && due.String != "" {
			d := due.String
			r.due = &d
		}
		if repeat.Valid && repeat.String != "" {
			r.repeat = &Repeat{}
			if err := json.Unmarshal([]byte(repeat.String), r.repeat); err != nil {
				return nil, fmt.Errorf("read repeat of task revision %d: %w", r.id, err)
			}
		}
		if err := json.Unmarshal([]byte(steps), &r.steps); err != nil {
			return nil, fmt.Errorf("read steps of task revision %d: %w", r.id, err)
		}
		if err := json.Unmarshal([]byte(categories), &r.categories); err != nil {
			return nil, fmt.Errorf("read categories of task revision %d: %w", r.id, err)
		}
		r.assignee = assignee.String
		if len(out) == 0 || out[len(out)-1].task.id != t.id {
			out = append(out, &state{task: t})
		}
		rr := r
		out[len(out)-1].add(&rr)
	}
	return out, rows.Err()
}

func stateOf(ctx context.Context, q store.Queryer, gTaskID int64) (*state, error) {
	states, err := statesWhere(ctx, q, `"g_task"."id" = ?`, gTaskID)
	if err != nil || len(states) == 0 {
		return nil, err
	}
	return states[0], nil
}

// mine is a customer's own state of a task, from the task projection.
type mine struct {
	myDay      sql.NullString
	myDayAt    sql.NullTime
	remindAt   sql.NullTime
	remindedAt sql.NullTime
}

// minesOf reads a mailbox's own state of every task it has one for.
func minesOf(ctx context.Context, q store.Queryer, mailboxID int64) (map[int64]mine, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT "g_task_id", "my_day", "my_day_at", "remind_at", "reminded_at" FROM "task" WHERE "mailbox_id" = ?`, mailboxID)
	if err != nil {
		return nil, fmt.Errorf("list own task state: %w", err)
	}
	defer rows.Close()
	out := map[int64]mine{}
	for rows.Next() {
		var id int64
		var m mine
		if err := rows.Scan(&id, &m.myDay, &m.myDayAt, &m.remindAt, &m.remindedAt); err != nil {
			return nil, fmt.Errorf("scan own task state: %w", err)
		}
		out[id] = m
	}
	return out, rows.Err()
}

// render is a task as the holder of listID sees it, members being the
// members of the list now.
func render(st *state, listID int64, m mine, members []string) Task {
	r := st.win
	t := Task{
		TaskID:       st.task.id,
		ListID:       listID,
		FederationID: st.task.fedID,
		Title:        r.title,
		Note:         r.note,
		IsImportant:  r.important,
		IsDone:       r.done,
		DoneAt:       rfc3339Ptr(r.doneAt),
		DueDate:      r.due,
		Repeat:       r.repeat,
		Steps:        make([]Step, 0, len(r.steps)),
		Categories:   append([]string{}, r.categories...),
		Position:     r.position,
		MyDayAt:      rfc3339Ptr(m.myDayAt),
		RemindAt:     rfc3339Ptr(m.remindAt),
		RemindedAt:   rfc3339Ptr(m.remindedAt),
		CreatedAt:    rfc3339(st.task.createdAt),
		CreatedBy:    st.task.createdBy,
		ChangedBy:    r.changedBy,
		Deleted:      st.deleted,
	}
	if m.myDay.Valid && m.myDay.String != "" {
		d := m.myDay.String
		t.MyDay = &d
	}
	if at, err := federation.ParseTimestamp(r.changedAt); err == nil {
		t.ChangedAt = rfc3339(at)
	}
	if r.assignee != "" && contains(members, r.assignee) {
		a := r.assignee
		t.Assignee = &a
	}
	for _, s := range r.steps {
		t.Steps = append(t.Steps, Step{ID: s.ID, Title: s.Title, IsDone: s.Done})
	}
	return t
}

// sortTasks orders tasks as RFC 16.3 says a list sorted by hand is: by
// position, and equal positions by federation id.
func sortTasks(tasks []Task) {
	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].Position != tasks[j].Position {
			return tasks[i].Position < tasks[j].Position
		}
		return tasks[i].FederationID < tasks[j].FederationID
	})
}

// ListTasks returns the tasks of the customer's lists, completed ones
// included and deleted ones not. A list they do not hold gives nothing.
func (s *Service) ListTasks(ctx context.Context, customerID int64, listIDs []int64) ([]Task, error) {
	out := []Task{}
	for _, listID := range listIDs {
		h, err := s.hold(ctx, s.db, customerID, listID)
		if err != nil {
			return nil, err
		}
		if h == nil || h.latest.status != statusActive {
			continue
		}
		tasks, err := s.tasksOf(ctx, s.db, h.p, false)
		if err != nil {
			return nil, err
		}
		out = append(out, tasks...)
	}
	return out, nil
}

// tasksOf renders the tasks of one held list, deleted ones only when asked.
func (s *Service) tasksOf(ctx context.Context, q store.Queryer, p *projection, deleted bool) ([]Task, error) {
	states, err := statesWhere(ctx, q, `"g_task"."g_task_list_id" = ?`, p.gListID)
	if err != nil {
		return nil, err
	}
	mines, err := minesOf(ctx, q, p.mailboxID)
	if err != nil {
		return nil, err
	}
	members, err := membersOf(ctx, q, p.gListID)
	if err != nil {
		return nil, err
	}
	out := []Task{}
	for _, st := range states {
		if st.deleted && !deleted {
			continue
		}
		out = append(out, render(st, p.id, mines[st.task.id], members))
	}
	sortTasks(out)
	return out, nil
}

// membersOf returns the members of a list at its latest revision.
func membersOf(ctx context.Context, q store.Queryer, gListID int64) ([]string, error) {
	r, err := latestRevision(ctx, q, gListID)
	if err != nil || r == nil {
		return nil, err
	}
	return r.members, nil
}

func contains(list []string, address string) bool {
	for _, a := range list {
		if strings.EqualFold(a, address) {
			return true
		}
	}
	return false
}

func without(list []string, drop []string) []string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		if !contains(drop, a) {
			out = append(out, a)
		}
	}
	return out
}

func stringArgs(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}
