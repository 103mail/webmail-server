package federation

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
)

// The kinds of envelope the tasks extension adds, on version 0.3 (RFC 16.2,
// 16.3, 16.5). They are drained by the mail loop and retried like mail.
const (
	KindTaskList      = "task_list"
	KindTaskListLeave = "task_list_leave"
	KindTask          = "task"
)

// Error codes of the tasks extension (RFC 16.2, 6.3).
const (
	ErrOwnerMismatch = "owner_mismatch"
	ErrListDeleted   = "list_deleted"
)

// ErrWrongOwner is what a TaskDeliverer's error matches when an envelope
// names another owner for a list this Server holds.
var ErrWrongOwner = errors.New("the list has another owner")

// ErrListGone is what a TaskDeliverer's error matches when a task is for a
// list that is deleted, or from which every recipient was removed. It is
// answered 410 list_deleted, which the Origin does not retry or bounce (RFC
// 16.2, 16.6).
var ErrListGone = errors.New("the list is deleted for its recipients")

// ErrBadTask is what a TaskDeliverer's error matches when a task cannot be
// stored as it came, such as a task id already held in another list.
var ErrBadTask = errors.New("the task does not fit what is held")

// The statuses of a list and of a task (RFC 16.2, 16.3).
const (
	TaskStatusActive  = "active"
	TaskStatusDeleted = "deleted"
)

// Field bounds of RFC 16.3.
const (
	maxTaskNoteBytes = 65536
	maxTaskSteps     = 100
	maxCategories    = 25
	maxTaskEvery     = 999
)

// TaskListEnvelope carries a list as its owner's Domain says it now is (RFC
// 16.2). The members of other kinds are read only to refuse an envelope that
// carries one.
type TaskListEnvelope struct {
	Version      string          `json:"version"`
	Kind         string          `json:"kind"`
	EnvelopeID   string          `json:"envelope_id"`
	OriginDomain string          `json:"origin_domain"`
	OriginSentAt string          `json:"origin_sent_at"`
	Thread       json.RawMessage `json:"thread,omitempty"`
	Chat         json.RawMessage `json:"chat,omitempty"`
	Message      json.RawMessage `json:"message,omitempty"`
	Meeting      json.RawMessage `json:"meeting,omitempty"`
	Attachments  json.RawMessage `json:"attachments,omitempty"`
	Task         json.RawMessage `json:"task,omitempty"`
	Leave        json.RawMessage `json:"leave,omitempty"`
	TaskList     TaskList        `json:"task_list"`
	Recipients   []string        `json:"recipients"`
}

// TaskList is the whole list at one revision (RFC 16.2).
type TaskList struct {
	FederationID string    `json:"federation_id"`
	Revision     int       `json:"revision"`
	ChangedAt    string    `json:"changed_at"`
	Status       string    `json:"status"`
	Owner        Organizer `json:"owner"`
	Name         string    `json:"name"`
	Members      []string  `json:"members"`
	Removed      []string  `json:"removed,omitempty"`
}

// TaskListRef names the list a task or a leave is for. Only the members a
// kind needs are read (RFC 16.3, 16.5).
type TaskListRef struct {
	FederationID string    `json:"federation_id"`
	Owner        Organizer `json:"owner"`
	Revision     int       `json:"revision,omitempty"`
}

// TaskEnvelope carries one task as the member who changed it left it (RFC
// 16.3).
type TaskEnvelope struct {
	Version      string          `json:"version"`
	Kind         string          `json:"kind"`
	EnvelopeID   string          `json:"envelope_id"`
	OriginDomain string          `json:"origin_domain"`
	OriginSentAt string          `json:"origin_sent_at"`
	Thread       json.RawMessage `json:"thread,omitempty"`
	Chat         json.RawMessage `json:"chat,omitempty"`
	Message      json.RawMessage `json:"message,omitempty"`
	Meeting      json.RawMessage `json:"meeting,omitempty"`
	Attachments  json.RawMessage `json:"attachments,omitempty"`
	Leave        json.RawMessage `json:"leave,omitempty"`
	TaskList     TaskListRef     `json:"task_list"`
	Task         *Task           `json:"task"`
	History      bool            `json:"history,omitempty"`
	Recipients   []string        `json:"recipients"`
}

// Task is one task, whole, at one revision (RFC 16.3).
type Task struct {
	FederationID string      `json:"federation_id"`
	RevisionID   string      `json:"revision_id"`
	ChangedAt    string      `json:"changed_at"`
	ChangedBy    string      `json:"changed_by"`
	CreatedAt    string      `json:"created_at"`
	CreatedBy    string      `json:"created_by"`
	Status       string      `json:"status"`
	Title        string      `json:"title"`
	Note         string      `json:"note"`
	Important    bool        `json:"important"`
	Done         bool        `json:"done"`
	DoneAt       string      `json:"done_at,omitempty"`
	Due          *string     `json:"due,omitempty"`
	Repeat       *TaskRepeat `json:"repeat,omitempty"`
	Steps        []TaskStep  `json:"steps"`
	// Categories are names, in the member's order; absent is none.
	Categories []string `json:"categories,omitempty"`
	// Assignee is the member the task is assigned to; absent is nobody.
	Assignee string  `json:"assignee,omitempty"`
	Position float64 `json:"position"`
}

// TaskRepeat is how a task repeats (RFC 16.3). A member it does not know is
// refused as unsupported_repeat, not ignored, since ignoring it would give
// the task another rule here than everywhere else.
type TaskRepeat struct {
	Every    int      `json:"every"`
	Unit     string   `json:"unit"`
	Weekdays []string `json:"weekdays,omitempty"`
}

// ErrUnknownRepeat is the error decoding a repeat with a member RFC 16.3
// does not define.
type ErrUnknownRepeat struct{ Member string }

func (e *ErrUnknownRepeat) Error() string { return "repeat has the unknown member " + e.Member }

// UnmarshalJSON refuses members of repeat that RFC 16.3 does not define.
func (r *TaskRepeat) UnmarshalJSON(raw []byte) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		return err
	}
	for name := range members {
		switch name {
		case "every", "unit", "weekdays":
		default:
			return &ErrUnknownRepeat{Member: name}
		}
	}
	type plain TaskRepeat
	var p plain
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&p); err != nil {
		return err
	}
	*r = TaskRepeat(p)
	return nil
}

// Validate checks a repeat by RFC 16.3: every from 1 to 999, a known unit,
// and weekdays only for a weekly one, each once.
func (r *TaskRepeat) Validate() error {
	if r.Every < 1 || r.Every > maxTaskEvery {
		return fmt.Errorf("repeat.every is from 1 to %d", maxTaskEvery)
	}
	switch r.Unit {
	case "day", "month", "year":
		if len(r.Weekdays) > 0 {
			return fmt.Errorf("repeat.weekdays is only for a weekly repeat")
		}
	case "week":
		if len(r.Weekdays) > 7 {
			return fmt.Errorf("repeat.weekdays holds at most 7 days")
		}
		var seen []string
		for _, d := range r.Weekdays {
			if !slices.Contains(weekdayCodes, d) || slices.Contains(seen, d) {
				return fmt.Errorf("repeat.weekdays holds %q, which is not a weekday code or is there twice", d)
			}
			seen = append(seen, d)
		}
	default:
		return fmt.Errorf("repeat.unit is day, week, month or year")
	}
	return nil
}

// weekdayCodes are the codes of RFC 15.6, which RFC 16.3 reuses.
var weekdayCodes = []string{"mo", "tu", "we", "th", "fr", "sa", "su"}

// TaskStep is one step of a task.
type TaskStep struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Done  bool   `json:"done"`
}

// TaskLeave is a member leaving a list (RFC 16.5).
type TaskLeave struct {
	MemberEmail string `json:"member_email"`
	LeftAt      string `json:"left_at"`
}

// TaskLeaveEnvelope tells the owner's Domain that a member left (RFC 16.5).
type TaskLeaveEnvelope struct {
	Version      string          `json:"version"`
	Kind         string          `json:"kind"`
	EnvelopeID   string          `json:"envelope_id"`
	OriginDomain string          `json:"origin_domain"`
	OriginSentAt string          `json:"origin_sent_at"`
	Thread       json.RawMessage `json:"thread,omitempty"`
	Chat         json.RawMessage `json:"chat,omitempty"`
	Message      json.RawMessage `json:"message,omitempty"`
	Meeting      json.RawMessage `json:"meeting,omitempty"`
	Attachments  json.RawMessage `json:"attachments,omitempty"`
	Task         json.RawMessage `json:"task,omitempty"`
	TaskList     TaskListRef     `json:"task_list"`
	Leave        *TaskLeave      `json:"leave"`
	Recipients   []string        `json:"recipients"`
}

// IsDate reports whether v is a date in the form YYYY-MM-DD.
func IsDate(v string) bool {
	if len(v) != len("2006-01-02") {
		return false
	}
	_, err := time.Parse("2006-01-02", v)
	return err == nil
}

// ValidUUID reports whether v is a UUID in its canonical lowercase form, as
// every federation id is.
func ValidUUID(v string) bool { return validUUID(v) }

func absentAll(raw ...json.RawMessage) bool {
	for _, r := range raw {
		if !absent(r) {
			return false
		}
	}
	return true
}

// Validate checks every field rule of RFC 16.2.
func (e *TaskListEnvelope) Validate() *Rejection {
	if r := validateOuter(e.Version, e.EnvelopeID, e.OriginDomain, e.OriginSentAt, e.Recipients); r != nil {
		return r
	}
	if e.Kind != KindTaskList {
		return reject(400, ErrSchemaViolation, "kind must be task_list")
	}
	if !absentAll(e.Thread, e.Chat, e.Message, e.Meeting, e.Attachments, e.Task, e.Leave) {
		return reject(400, ErrSchemaViolation, "a list envelope carries no thread, chat, message, meeting, attachments, task or leave")
	}
	l := &e.TaskList
	if !validUUID(l.FederationID) {
		return reject(400, ErrSchemaViolation, "task_list.federation_id is not a UUID")
	}
	if l.Revision < 1 {
		return reject(400, ErrSchemaViolation, "task_list.revision is 1 or more")
	}
	if _, err := ParseTimestamp(l.ChangedAt); err != nil {
		return reject(400, ErrSchemaViolation, "task_list.changed_at is not an RFC 3339 UTC timestamp")
	}
	if l.Status != TaskStatusActive && l.Status != TaskStatusDeleted {
		return reject(400, ErrSchemaViolation, "task_list.status is active or deleted")
	}
	// Only the owner's Domain sends a list (RFC 16.2).
	if !validAddress(l.Owner.Email) || !strings.EqualFold(DomainOf(l.Owner.Email), e.OriginDomain) {
		return reject(400, ErrSchemaViolation, "task_list.owner.email is not an address on "+e.OriginDomain)
	}
	if len(l.Owner.Name) > maxSenderNameBytes {
		return reject(400, ErrSchemaViolation, "task_list.owner.name exceeds 255 bytes")
	}
	if l.Name == "" || len(l.Name) > maxTitleBytes {
		return reject(400, ErrSchemaViolation, "task_list.name is 1 to 255 bytes")
	}
	if len(l.Members) == 0 || len(l.Members) > maxMembers {
		return reject(400, ErrSchemaViolation, "task_list.members must hold between 1 and 1000 addresses")
	}
	for _, address := range l.Members {
		if !validAddress(address) {
			return reject(400, ErrSchemaViolation, "member is not an address: "+address)
		}
	}
	if !containsFold(l.Members, l.Owner.Email) {
		return reject(400, ErrSchemaViolation, "task_list.members leaves out the owner")
	}
	if len(l.Removed) > maxMembers {
		return reject(400, ErrSchemaViolation, "task_list.removed holds more than 1000 addresses")
	}
	for _, address := range l.Removed {
		if !validAddress(address) {
			return reject(400, ErrSchemaViolation, "task_list.removed entry is not an address: "+address)
		}
		if containsFold(l.Members, address) {
			return reject(400, ErrSchemaViolation, address+" is removed and a member")
		}
	}
	for _, address := range e.Recipients {
		if !containsFold(l.Members, address) && !containsFold(l.Removed, address) {
			return reject(400, ErrSchemaViolation, "recipient "+address+" is neither a member nor removed")
		}
	}
	return nil
}

// Validate checks every field rule of RFC 16.3.
func (e *TaskEnvelope) Validate() *Rejection {
	if r := validateOuter(e.Version, e.EnvelopeID, e.OriginDomain, e.OriginSentAt, e.Recipients); r != nil {
		return r
	}
	if e.Kind != KindTask {
		return reject(400, ErrSchemaViolation, "kind must be task")
	}
	if !absentAll(e.Thread, e.Chat, e.Message, e.Meeting, e.Attachments, e.Leave) {
		return reject(400, ErrSchemaViolation, "a task envelope carries no thread, chat, message, meeting, attachments or leave")
	}
	if !validUUID(e.TaskList.FederationID) {
		return reject(400, ErrSchemaViolation, "task_list.federation_id is not a UUID")
	}
	if !validAddress(e.TaskList.Owner.Email) {
		return reject(400, ErrSchemaViolation, "task_list.owner.email is not an address")
	}
	if e.TaskList.Revision < 1 {
		return reject(400, ErrSchemaViolation, "task_list.revision is 1 or more")
	}
	t := e.Task
	if t == nil {
		return reject(400, ErrSchemaViolation, "a task envelope carries task")
	}
	if !validUUID(t.FederationID) {
		return reject(400, ErrSchemaViolation, "task.federation_id is not a UUID")
	}
	if !validUUID(t.RevisionID) {
		return reject(400, ErrSchemaViolation, "task.revision_id is not a UUID")
	}
	for name, v := range map[string]string{"changed_at": t.ChangedAt, "created_at": t.CreatedAt} {
		if _, err := ParseTimestamp(v); err != nil {
			return reject(400, ErrSchemaViolation, "task."+name+" is not an RFC 3339 UTC timestamp")
		}
	}
	if !validAddress(t.ChangedBy) {
		return reject(400, ErrSchemaViolation, "task.changed_by is not an address")
	}
	// A Domain speaks for its own users, except in history, which the
	// owner's Domain alone sends (RFC 16.6).
	if e.History {
		if !strings.EqualFold(DomainOf(e.TaskList.Owner.Email), e.OriginDomain) {
			return reject(400, ErrSchemaViolation, "history comes from the owner's Domain")
		}
	} else if !strings.EqualFold(DomainOf(t.ChangedBy), e.OriginDomain) {
		return reject(400, ErrSchemaViolation, "task.changed_by is not an address on "+e.OriginDomain)
	}
	if !validAddress(t.CreatedBy) {
		return reject(400, ErrSchemaViolation, "task.created_by is not an address")
	}
	if t.Status != TaskStatusActive && t.Status != TaskStatusDeleted {
		return reject(400, ErrSchemaViolation, "task.status is active or deleted")
	}
	if t.Title == "" || len(t.Title) > maxTitleBytes {
		return reject(400, ErrSchemaViolation, "task.title is 1 to 255 bytes")
	}
	if len(t.Note) > maxTaskNoteBytes {
		return reject(400, ErrSchemaViolation, "task.note exceeds 65536 bytes")
	}
	if t.DoneAt != "" {
		if !t.Done {
			return reject(400, ErrSchemaViolation, "task.done_at is only for a task that is done")
		}
		if _, err := ParseTimestamp(t.DoneAt); err != nil {
			return reject(400, ErrSchemaViolation, "task.done_at is not an RFC 3339 UTC timestamp")
		}
	}
	if t.Due != nil && !IsDate(*t.Due) {
		return reject(400, ErrSchemaViolation, "task.due is not a date YYYY-MM-DD")
	}
	if t.Repeat != nil {
		if t.Due == nil {
			return reject(400, ErrUnsupportedRepeat, "task.repeat is only for a task with a due date")
		}
		if err := t.Repeat.Validate(); err != nil {
			return reject(400, ErrUnsupportedRepeat, err.Error())
		}
	}
	if t.Steps == nil {
		return reject(400, ErrSchemaViolation, "a task carries steps, empty or not")
	}
	if len(t.Steps) > maxTaskSteps {
		return reject(400, ErrSchemaViolation, "task.steps holds more than 100 steps")
	}
	var ids []string
	for _, s := range t.Steps {
		if !validUUID(s.ID) || slices.Contains(ids, s.ID) {
			return reject(400, ErrSchemaViolation, "a step id is not a UUID, or is there twice")
		}
		ids = append(ids, s.ID)
		if s.Title == "" || len(s.Title) > maxTitleBytes {
			return reject(400, ErrSchemaViolation, "a step title is 1 to 255 bytes")
		}
	}
	if err := ValidateCategories(t.Categories); err != nil {
		return reject(400, ErrSchemaViolation, "task."+err.Error())
	}
	if t.Assignee != "" && !validAddress(t.Assignee) {
		return reject(400, ErrSchemaViolation, "task.assignee is not an address")
	}
	if math.IsNaN(t.Position) || math.IsInf(t.Position, 0) {
		return reject(400, ErrSchemaViolation, "task.position is not a number")
	}
	return nil
}

// ValidateCategories checks the categories of a task by RFC 16.3: at most
// 25 names, each 1 to 255 bytes without white space around it, none twice
// when case is ignored.
func ValidateCategories(categories []string) error {
	if len(categories) > maxCategories {
		return fmt.Errorf("categories holds more than %d names", maxCategories)
	}
	seen := map[string]bool{}
	for _, c := range categories {
		if c == "" || len(c) > maxTitleBytes || strings.TrimSpace(c) != c {
			return fmt.Errorf("categories holds a name that is empty, over 255 bytes or has white space around it")
		}
		key := strings.ToLower(c)
		if seen[key] {
			return fmt.Errorf("categories holds %q twice", c)
		}
		seen[key] = true
	}
	return nil
}

// ValidAddress reports whether v is an addr-spec as envelopes carry them.
func ValidAddress(v string) bool { return validAddress(v) }

// Validate checks the field rules of RFC 16.5.
func (e *TaskLeaveEnvelope) Validate() *Rejection {
	if r := validateOuter(e.Version, e.EnvelopeID, e.OriginDomain, e.OriginSentAt, e.Recipients); r != nil {
		return r
	}
	if e.Kind != KindTaskListLeave {
		return reject(400, ErrSchemaViolation, "kind must be task_list_leave")
	}
	if !absentAll(e.Thread, e.Chat, e.Message, e.Meeting, e.Attachments, e.Task) {
		return reject(400, ErrSchemaViolation, "a leave carries no thread, chat, message, meeting, attachments or task")
	}
	if !validUUID(e.TaskList.FederationID) {
		return reject(400, ErrSchemaViolation, "task_list.federation_id is not a UUID")
	}
	if !validAddress(e.TaskList.Owner.Email) {
		return reject(400, ErrSchemaViolation, "task_list.owner.email is not an address")
	}
	l := e.Leave
	if l == nil {
		return reject(400, ErrSchemaViolation, "a leave carries leave")
	}
	if !validAddress(l.MemberEmail) || !strings.EqualFold(DomainOf(l.MemberEmail), e.OriginDomain) {
		return reject(400, ErrSchemaViolation, "leave.member_email is not an address on "+e.OriginDomain)
	}
	if strings.EqualFold(l.MemberEmail, e.TaskList.Owner.Email) {
		return reject(400, ErrSchemaViolation, "the owner cannot leave their own list")
	}
	if _, err := ParseTimestamp(l.LeftAt); err != nil {
		return reject(400, ErrSchemaViolation, "leave.left_at is not an RFC 3339 UTC timestamp")
	}
	if len(e.Recipients) != 1 || !strings.EqualFold(e.Recipients[0], e.TaskList.Owner.Email) {
		return reject(400, ErrSchemaViolation, "a leave goes to the owner alone")
	}
	return nil
}

// TaskDeliverer writes accepted lists, tasks and leaves into the tasks
// domain, and tells it how its own lists fared. Declared here and satisfied
// by *task.Service, so this package never imports that one.
type TaskDeliverer interface {
	// DeliverTaskList applies a list revision for its local recipients (RFC
	// 16.2). It returns how many it delivered to and the ones with no
	// account here. An error matching ErrWrongOwner is answered
	// owner_mismatch.
	DeliverTaskList(ctx context.Context, in TaskListInbound) (int, []string, error)
	// UndeliveredTaskList lists the recipients of an accepted list envelope
	// that have no account here, to answer a replay the same way (RFC 5.4).
	UndeliveredTaskList(ctx context.Context, in TaskListInbound) ([]string, error)
	// ReceiveTask stores a task revision (RFC 16.4, 16.6). An error matching
	// ErrNotMember is answered 425, ErrListGone 410, ErrWrongOwner and
	// ErrBadTask 400.
	ReceiveTask(ctx context.Context, in TaskInbound) error
	// ReceiveTaskLeave removes a member who left, at the owner's Domain
	// (RFC 16.5).
	ReceiveTaskLeave(ctx context.Context, in TaskLeaveInbound) error
	// TaskListUndelivered tells the owner that a list revision did not reach
	// some members, and drops the ones that cannot be reached (RFC 16.1,
	// 16.5). It is local and never leaves this Server.
	TaskListUndelivered(ctx context.Context, b TaskListBounce) error
}

// TaskListInbound is an accepted list revision.
type TaskListInbound struct {
	OriginDomain string
	TaskList     TaskList
	Recipients   []string
}

// TaskInbound is an accepted task revision.
type TaskInbound struct {
	OriginDomain string
	ListFedID    string
	OwnerEmail   string
	// ListRevision is the revision of the list the Origin held.
	ListRevision int
	Task         Task
	History      bool
	Recipients   []string
}

// TaskLeaveInbound is an accepted leave.
type TaskLeaveInbound struct {
	OriginDomain string
	ListFedID    string
	OwnerEmail   string
	MemberEmail  string
	LeftAt       time.Time
}

// TaskListBounce is a list revision that did not reach some of its
// recipients.
type TaskListBounce struct {
	GTaskListID int64
	ListFedID   string
	Name        string
	Recipients  []string
	PeerDomain  string
	HTTPStatus  int
	ErrorCode   string
	// Refused means the recipients do not exist at the peer (RFC 16.5).
	// Unreachable means their Domain does not do tasks (RFC 16.1). Both are
	// dropped from the list. Backfill means the revision timed out and is
	// sent again when the peer answers (RFC 6.4).
	Refused     bool
	Unreachable bool
	Backfill    bool
}

// TaskListOutbound is one list revision for one peer.
type TaskListOutbound struct {
	PeerDomain   string
	OriginDomain string
	TaskList     TaskList
	Recipients   []string
	// RelatedID is the local g_task_list.
	RelatedID int64
}

// TaskOutbound is one task revision for one peer.
type TaskOutbound struct {
	PeerDomain   string
	OriginDomain string
	ListFedID    string
	OwnerEmail   string
	ListRevision int
	Task         Task
	History      bool
	Recipients   []string
	// RelatedID is the local g_task.
	RelatedID int64
}

// TaskLeaveOutbound is a local member leaving a list owned elsewhere.
type TaskLeaveOutbound struct {
	PeerDomain   string
	OriginDomain string
	ListFedID    string
	OwnerEmail   string
	MemberEmail  string
	LeftAt       time.Time
	// RelatedID is the local g_task_list.
	RelatedID int64
}

// Outbox kinds of the tasks extension.
const (
	outboxTaskList      = KindTaskList
	outboxTaskListLeave = KindTaskListLeave
	outboxTask          = KindTask
)

func isTaskKind(kind string) bool {
	return kind == outboxTaskList || kind == outboxTaskListLeave || kind == outboxTask
}

// AttachTasks supplies the tasks domain. A Server that attaches it
// advertises tasks and version 0.3 (RFC 16.1), unless its config turns tasks
// off, which leaves it as if nothing was attached.
func (s *Service) AttachTasks(t TaskDeliverer) {
	if s.cfg != nil && s.cfg.Tasks != nil && !*s.cfg.Tasks {
		return
	}
	s.tasks = t
}

// Tasks reports whether a peer Domain implements the tasks extension, asking
// it again when what is pinned says no, as Calendar does. It fails when the
// Domain cannot be discovered at all. A Server without tasks reaches nobody.
func (s *Service) Tasks(ctx context.Context, domain string) (bool, error) {
	if s.tasks == nil {
		return false, nil
	}
	peer, err := s.Peer(ctx, domain, false)
	if err != nil {
		return false, err
	}
	if !advertisesTasks(peer) {
		if refreshed, err := s.Peer(ctx, domain, true); err == nil {
			peer = refreshed
		}
	}
	return advertisesTasks(peer), nil
}

func advertisesTasks(d *Descriptor) bool { return d.Tasks && d.Speaks(ChatVersion) }

// EnqueueTaskList writes a list revision to the outbox inside the caller's
// transaction. An owed revision of the same list for the same peer and
// recipients is dropped, as EnqueueMeeting does (RFC 16.2).
func (s *Service) EnqueueTaskList(ctx context.Context, tx *sql.Tx, out TaskListOutbound) error {
	if !s.Enabled() {
		return fmt.Errorf("federation is not configured")
	}
	envelopeID, err := NewUUID()
	if err != nil {
		return err
	}
	envelope := TaskListEnvelope{
		Version:      ChatVersion,
		Kind:         KindTaskList,
		EnvelopeID:   envelopeID,
		OriginDomain: out.OriginDomain,
		OriginSentAt: FormatTimestamp(s.db.Now()),
		TaskList:     out.TaskList,
		Recipients:   out.Recipients,
	}
	if err := s.supersede(ctx, tx, outboxTaskList, out.PeerDomain, out.RelatedID, func(body []byte) bool {
		var queued TaskListEnvelope
		return json.Unmarshal(body, &queued) == nil && sameSet(queued.Recipients, out.Recipients)
	}); err != nil {
		return err
	}
	return s.enqueueKind(ctx, tx, outboxTaskList, out.PeerDomain, out.OriginDomain, envelopeID, out.RelatedID, envelope)
}

// EnqueueTask writes a task revision to the outbox inside the caller's
// transaction. A queued revision of the same task for the same peer and
// recipients that no worker holds is dropped, waiting or owed, since the
// later one says everything it did (RFC 16.6).
func (s *Service) EnqueueTask(ctx context.Context, tx *sql.Tx, out TaskOutbound) error {
	if !s.Enabled() {
		return fmt.Errorf("federation is not configured")
	}
	envelopeID, err := NewUUID()
	if err != nil {
		return err
	}
	task := out.Task
	if task.Steps == nil {
		task.Steps = []TaskStep{}
	}
	envelope := TaskEnvelope{
		Version:      ChatVersion,
		Kind:         KindTask,
		EnvelopeID:   envelopeID,
		OriginDomain: out.OriginDomain,
		OriginSentAt: FormatTimestamp(s.db.Now()),
		TaskList: TaskListRef{FederationID: out.ListFedID, Owner: Organizer{Email: out.OwnerEmail},
			Revision: out.ListRevision},
		Task:       &task,
		History:    out.History,
		Recipients: out.Recipients,
	}
	if err := s.supersedeQueued(ctx, tx, outboxTask, out.PeerDomain, out.RelatedID, func(body []byte) bool {
		var queued TaskEnvelope
		return json.Unmarshal(body, &queued) == nil && queued.Task != nil &&
			queued.Task.FederationID == task.FederationID && sameSet(queued.Recipients, out.Recipients)
	}); err != nil {
		return err
	}
	return s.enqueueKind(ctx, tx, outboxTask, out.PeerDomain, out.OriginDomain, envelopeID, out.RelatedID, envelope)
}

// EnqueueTaskLeave writes a leave for the owner's Domain to the outbox
// inside the caller's transaction (RFC 16.5).
func (s *Service) EnqueueTaskLeave(ctx context.Context, tx *sql.Tx, out TaskLeaveOutbound) error {
	if !s.Enabled() {
		return fmt.Errorf("federation is not configured")
	}
	envelopeID, err := NewUUID()
	if err != nil {
		return err
	}
	envelope := TaskLeaveEnvelope{
		Version:      ChatVersion,
		Kind:         KindTaskListLeave,
		EnvelopeID:   envelopeID,
		OriginDomain: out.OriginDomain,
		OriginSentAt: FormatTimestamp(s.db.Now()),
		TaskList:     TaskListRef{FederationID: out.ListFedID, Owner: Organizer{Email: out.OwnerEmail}},
		Leave:        &TaskLeave{MemberEmail: out.MemberEmail, LeftAt: FormatTimestamp(out.LeftAt)},
		Recipients:   []string{out.OwnerEmail},
	}
	return s.enqueueKind(ctx, tx, outboxTaskListLeave, out.PeerDomain, out.OriginDomain, envelopeID, out.RelatedID, envelope)
}

// supersedeQueued is supersede for rows that wait to be sent as well as
// owed ones. A row a worker holds is left to finish: it may be on the wire.
func (s *Service) supersedeQueued(ctx context.Context, tx *sql.Tx, kind, peer string, relatedID int64,
	match func(body []byte) bool) error {
	if relatedID == 0 {
		return nil
	}
	now := s.db.Now()
	rows, err := tx.QueryContext(ctx,
		`SELECT "id", "body" FROM "federation_outbox" WHERE "kind" = ? AND "peer_domain" = ? `+
			`AND "related_id" = ? AND "status" IN ('pending', 'owed') `+
			`AND ("claimed_until" IS NULL OR "claimed_until" < ?)`, kind, peer, relatedID, now)
	if err != nil {
		return fmt.Errorf("list queued %s envelopes: %w", kind, err)
	}
	var stale []int64
	for rows.Next() {
		var id int64
		var body string
		if err := rows.Scan(&id, &body); err != nil {
			rows.Close()
			return fmt.Errorf("scan queued %s envelope: %w", kind, err)
		}
		if match([]byte(body)) {
			stale = append(stale, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list queued %s envelopes: %w", kind, err)
	}
	for _, id := range stale {
		if _, err := tx.ExecContext(ctx,
			`UPDATE "federation_outbox" SET "status" = 'superseded' WHERE "id" = ?`, id); err != nil {
			return fmt.Errorf("supersede envelope %d: %w", id, err)
		}
	}
	return nil
}

// receiveTasks is Receive for an envelope of the tasks extension, from the
// point where the request is authenticated and its nonce claimed.
func (s *Service) receiveTasks(ctx context.Context, req *Request, kind string) (*Accepted, *Rejection) {
	if s.tasks == nil {
		return nil, reject(400, ErrUnsupportedKind, "this Domain does not do tasks")
	}
	switch kind {
	case KindTask:
		return s.receiveTask(ctx, req)
	case KindTaskListLeave:
		return s.receiveTaskLeave(ctx, req)
	}
	var envelope TaskListEnvelope
	if err := json.Unmarshal(req.Body, &envelope); err != nil {
		return nil, reject(400, ErrMalformedEnvelope, "envelope is not JSON")
	}
	if r := envelope.Validate(); r != nil {
		return nil, r
	}
	// The triple check of RFC 9.6, with the owner in the role of the sender.
	if !strings.EqualFold(envelope.OriginDomain, req.Sender) {
		return nil, reject(401, ErrSenderMismatch, "origin_domain does not match X-Federation-Sender")
	}
	if !strings.EqualFold(DomainOf(envelope.TaskList.Owner.Email), req.Sender) {
		return nil, reject(401, ErrSenderMismatch, "the owner is not on the sending Domain")
	}
	if r := recipientsOn(envelope.Recipients, req.Destination); r != nil {
		return nil, r
	}
	l := envelope.TaskList
	l.Owner.Email = strings.ToLower(l.Owner.Email)
	l.Members = withoutMailerDaemon(lowercase(l.Members))
	l.Removed = lowercase(l.Removed)
	l.ChangedAt = normal(l.ChangedAt)
	in := TaskListInbound{OriginDomain: envelope.OriginDomain, TaskList: l, Recipients: lowercase(envelope.Recipients)}

	seen, err := s.alreadyAccepted(ctx, req.Sender, envelope.EnvelopeID)
	if err != nil {
		return nil, reject(500, ErrServerError, err.Error())
	}
	if seen {
		refused, err := s.tasks.UndeliveredTaskList(ctx, in)
		if err != nil {
			return nil, reject(500, ErrServerError, err.Error())
		}
		return accepted(envelope.EnvelopeID, refused), nil
	}
	if r := s.rateLimited(ctx, req.Sender, limitTask); r != nil {
		return nil, r
	}
	delivered, refused, err := s.tasks.DeliverTaskList(ctx, in)
	if errors.Is(err, ErrWrongOwner) {
		return nil, reject(400, ErrOwnerMismatch, err.Error())
	}
	if err != nil {
		s.log.Error("inbound list failed", "sender", req.Sender, "envelope", envelope.EnvelopeID, "error", err)
		return nil, reject(500, ErrServerError, "could not store the list")
	}
	if delivered == 0 && len(refused) > 0 {
		return nil, reject(404, ErrNoRecipients, "no recipient is known here")
	}
	s.recordAcceptedOrLog(ctx, req.Sender, envelope.EnvelopeID, limitTask)
	s.log.Info("list accepted", "sender", req.Sender, "envelope", envelope.EnvelopeID,
		"list", l.FederationID, "revision", l.Revision, "refused", len(refused))
	return accepted(envelope.EnvelopeID, refused), nil
}

func (s *Service) receiveTask(ctx context.Context, req *Request) (*Accepted, *Rejection) {
	var envelope TaskEnvelope
	if err := json.Unmarshal(req.Body, &envelope); err != nil {
		var unknown *ErrUnknownRepeat
		if errors.As(err, &unknown) {
			return nil, reject(400, ErrUnsupportedRepeat, unknown.Error())
		}
		return nil, reject(400, ErrMalformedEnvelope, "envelope is not JSON")
	}
	if r := envelope.Validate(); r != nil {
		return nil, r
	}
	if !strings.EqualFold(envelope.OriginDomain, req.Sender) {
		return nil, reject(401, ErrSenderMismatch, "origin_domain does not match X-Federation-Sender")
	}
	if r := recipientsOn(envelope.Recipients, req.Destination); r != nil {
		return nil, r
	}
	seen, err := s.alreadyAccepted(ctx, req.Sender, envelope.EnvelopeID)
	if err != nil {
		return nil, reject(500, ErrServerError, err.Error())
	}
	if seen {
		return accepted(envelope.EnvelopeID, nil), nil
	}
	if r := s.rateLimited(ctx, req.Sender, limitTask); r != nil {
		return nil, r
	}
	t := *envelope.Task
	t.ChangedAt, t.CreatedAt = normal(t.ChangedAt), normal(t.CreatedAt)
	if t.DoneAt != "" {
		t.DoneAt = normal(t.DoneAt)
	}
	t.ChangedBy, t.CreatedBy = strings.ToLower(t.ChangedBy), strings.ToLower(t.CreatedBy)
	err = s.tasks.ReceiveTask(ctx, TaskInbound{
		OriginDomain: envelope.OriginDomain,
		ListFedID:    envelope.TaskList.FederationID,
		OwnerEmail:   strings.ToLower(envelope.TaskList.Owner.Email),
		ListRevision: envelope.TaskList.Revision,
		Task:         t,
		History:      envelope.History,
		Recipients:   lowercase(envelope.Recipients),
	})
	switch {
	case errors.Is(err, ErrNotMember):
		// Not recorded as accepted: the revision that adds this Domain's
		// users may still be on its way (RFC 16.6).
		return nil, reject(http.StatusTooEarly, ErrNotAMember, err.Error())
	case errors.Is(err, ErrListGone):
		return nil, reject(http.StatusGone, ErrListDeleted, err.Error())
	case errors.Is(err, ErrWrongOwner):
		return nil, reject(400, ErrOwnerMismatch, err.Error())
	case errors.Is(err, ErrBadTask):
		return nil, reject(400, ErrSchemaViolation, err.Error())
	case err != nil:
		s.log.Error("inbound task failed", "sender", req.Sender, "envelope", envelope.EnvelopeID, "error", err)
		return nil, reject(500, ErrServerError, "could not store the task")
	}
	s.recordAcceptedOrLog(ctx, req.Sender, envelope.EnvelopeID, limitTask)
	return accepted(envelope.EnvelopeID, nil), nil
}

func (s *Service) receiveTaskLeave(ctx context.Context, req *Request) (*Accepted, *Rejection) {
	var envelope TaskLeaveEnvelope
	if err := json.Unmarshal(req.Body, &envelope); err != nil {
		return nil, reject(400, ErrMalformedEnvelope, "envelope is not JSON")
	}
	if r := envelope.Validate(); r != nil {
		return nil, r
	}
	if !strings.EqualFold(envelope.OriginDomain, req.Sender) {
		return nil, reject(401, ErrSenderMismatch, "origin_domain does not match X-Federation-Sender")
	}
	if r := recipientsOn(envelope.Recipients, req.Destination); r != nil {
		return nil, r
	}
	seen, err := s.alreadyAccepted(ctx, req.Sender, envelope.EnvelopeID)
	if err != nil {
		return nil, reject(500, ErrServerError, err.Error())
	}
	if seen {
		return accepted(envelope.EnvelopeID, nil), nil
	}
	if r := s.rateLimited(ctx, req.Sender, limitTask); r != nil {
		return nil, r
	}
	leftAt, _ := ParseTimestamp(envelope.Leave.LeftAt)
	if err := s.tasks.ReceiveTaskLeave(ctx, TaskLeaveInbound{
		OriginDomain: envelope.OriginDomain,
		ListFedID:    envelope.TaskList.FederationID,
		OwnerEmail:   strings.ToLower(envelope.TaskList.Owner.Email),
		MemberEmail:  strings.ToLower(envelope.Leave.MemberEmail),
		LeftAt:       leftAt,
	}); err != nil {
		s.log.Error("inbound leave failed", "sender", req.Sender, "envelope", envelope.EnvelopeID, "error", err)
		return nil, reject(500, ErrServerError, "could not record the leave")
	}
	s.recordAcceptedOrLog(ctx, req.Sender, envelope.EnvelopeID, limitTask)
	return accepted(envelope.EnvelopeID, nil), nil
}

// afterTaskAttempt tells the tasks domain what became of a list revision it
// sent: who was refused, whose Domain does not do tasks, and who has not
// been reached yet. A task or a leave that fails is only logged: a 410 means
// the list is gone for its recipients and is not bounced (RFC 16.2), and a
// later task says everything an earlier one did.
func (s *Service) afterTaskAttempt(ctx context.Context, row outboxRow, httpStatus int, code string,
	refused []Refusal, failed, backfill bool) {
	if s.tasks == nil {
		return
	}
	if row.Kind != outboxTaskList {
		if (failed && httpStatus != http.StatusGone) || backfill {
			s.log.Warn("a task envelope did not arrive", "kind", row.Kind, "peer", row.PeerDomain,
				"envelope", row.EnvelopeID, "status", httpStatus, "error", code)
		}
		return
	}
	var envelope TaskListEnvelope
	if err := json.Unmarshal(row.Body, &envelope); err != nil {
		s.log.Error("could not read a list envelope after sending it", "id", row.ID, "error", err)
		return
	}
	b := TaskListBounce{
		GTaskListID: row.RelatedID,
		ListFedID:   envelope.TaskList.FederationID,
		Name:        envelope.TaskList.Name,
		PeerDomain:  row.PeerDomain,
		HTTPStatus:  httpStatus,
		ErrorCode:   code,
	}
	switch {
	case !failed && !backfill:
		for _, r := range refused {
			// Only a member can be refused into leaving the list; a removed
			// address was being told it is out already.
			if r.Error == ErrUnknownRecipient && containsFold(envelope.Recipients, r.Address) &&
				containsFold(envelope.TaskList.Members, r.Address) {
				b.Recipients = append(b.Recipients, r.Address)
			}
		}
		if len(b.Recipients) == 0 {
			return
		}
		b.Refused, b.ErrorCode = true, ErrUnknownRecipient
	case backfill:
		b.Recipients, b.Backfill = envelope.Recipients, true
	default:
		b.Recipients = envelope.Recipients
		switch {
		case httpStatus == http.StatusNotFound:
			b.Refused = true
		case code == ErrUnsupportedKind || code == ErrUnsupportedVersion:
			b.Unreachable = true
		}
		if b.Refused || b.Unreachable {
			b.Recipients = slices.DeleteFunc(slices.Clone(b.Recipients), func(a string) bool {
				return !containsFold(envelope.TaskList.Members, a)
			})
			if len(b.Recipients) == 0 {
				return
			}
		}
	}
	if err := s.tasks.TaskListUndelivered(ctx, b); err != nil {
		s.log.Error("could not tell the owner about a list", "envelope", row.EnvelopeID, "error", err)
	}
}
