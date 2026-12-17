package federation

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/103mail/webmail-server/internal/store"
	"github.com/103mail/webmail-server/internal/store/storetest"
)

// validTaskList is the example of RFC 16.2.
func validTaskList() TaskListEnvelope {
	return TaskListEnvelope{
		Version:      ChatVersion,
		Kind:         KindTaskList,
		EnvelopeID:   "018f4d2b-9f21-7890-abcd-ef01234567a0",
		OriginDomain: "peer.test",
		OriginSentAt: FormatTimestamp(time.Now()),
		TaskList: TaskList{
			FederationID: "018f4d2b-9f21-7890-abcd-ef01234567a1",
			Revision:     2,
			ChangedAt:    "2026-12-17T10:00:00.000Z",
			Status:       TaskStatusActive,
			Owner:        Organizer{Email: "alice@peer.test", Name: "Alice"},
			Name:         "Groceries",
			Members:      []string{"alice@peer.test", "bob@example.test"},
		},
		Recipients: []string{"bob@example.test"},
	}
}

// validTask is the example of RFC 16.3, from a member on peer.test.
func validTask() TaskEnvelope {
	due := "2026-12-18"
	return TaskEnvelope{
		Version:      ChatVersion,
		Kind:         KindTask,
		EnvelopeID:   "018f4d2b-9f21-7890-abcd-ef01234567b0",
		OriginDomain: "peer.test",
		OriginSentAt: FormatTimestamp(time.Now()),
		TaskList: TaskListRef{FederationID: "018f4d2b-9f21-7890-abcd-ef01234567a1",
			Owner: Organizer{Email: "alice@peer.test"}, Revision: 2},
		Task: &Task{
			FederationID: "018f4d2b-9f21-7890-abcd-ef01234567b1",
			RevisionID:   "018f4d2b-9f21-7890-abcd-ef01234567b2",
			ChangedAt:    "2026-12-17T10:01:00.000Z",
			ChangedBy:    "alice@peer.test",
			CreatedAt:    "2026-12-17T10:00:00.000Z",
			CreatedBy:    "alice@peer.test",
			Status:       TaskStatusActive,
			Title:        "Milk",
			Due:          &due,
			Repeat:       &TaskRepeat{Every: 1, Unit: "week", Weekdays: []string{"fr"}},
			Steps:        []TaskStep{{ID: "018f4d2b-9f21-7890-abcd-ef01234567b3", Title: "Oat milk"}},
			Position:     1,
		},
		Recipients: []string{"bob@example.test"},
	}
}

func validLeave() TaskLeaveEnvelope {
	return TaskLeaveEnvelope{
		Version:      ChatVersion,
		Kind:         KindTaskListLeave,
		EnvelopeID:   "018f4d2b-9f21-7890-abcd-ef01234567c0",
		OriginDomain: "peer.test",
		OriginSentAt: FormatTimestamp(time.Now()),
		TaskList: TaskListRef{FederationID: "018f4d2b-9f21-7890-abcd-ef01234567a1",
			Owner: Organizer{Email: "alice@example.test"}},
		Leave:      &TaskLeave{MemberEmail: "pete@peer.test", LeftAt: "2026-12-17T10:00:00.000Z"},
		Recipients: []string{"alice@example.test"},
	}
}

// The field rules of RFC 16.2, 16.3 and 16.5 reject, with the code each
// section gives.
func TestTaskEnvelopeFieldRules(t *testing.T) {
	if l, tk, lv := validTaskList(), validTask(), validLeave(); l.Validate() != nil || tk.Validate() != nil || lv.Validate() != nil {
		t.Fatalf("the examples are refused: %v, %v, %v", l.Validate(), tk.Validate(), lv.Validate())
	}
	lists := map[string]func(*TaskListEnvelope){
		"revision 0":             func(e *TaskListEnvelope) { e.TaskList.Revision = 0 },
		"an unknown status":      func(e *TaskListEnvelope) { e.TaskList.Status = "archived" },
		"no name":                func(e *TaskListEnvelope) { e.TaskList.Name = "" },
		"the owner not a member": func(e *TaskListEnvelope) { e.TaskList.Members = []string{"bob@example.test"} },
		"a bad federation id":    func(e *TaskListEnvelope) { e.TaskList.FederationID = "x" },
		"a message too":          func(e *TaskListEnvelope) { e.Message = json.RawMessage(`{}`) },
		"no recipients":          func(e *TaskListEnvelope) { e.Recipients = nil },
	}
	for name, change := range lists {
		e := validTaskList()
		change(&e)
		if r := e.Validate(); r == nil {
			t.Errorf("list with %s was accepted", name)
		}
	}
	tasks := map[string]func(*TaskEnvelope){
		"no task":                   func(e *TaskEnvelope) { e.Task = nil },
		"an empty title":            func(e *TaskEnvelope) { e.Task.Title = "" },
		"a long title":              func(e *TaskEnvelope) { e.Task.Title = strings.Repeat("x", 256) },
		"a long note":               func(e *TaskEnvelope) { e.Task.Note = strings.Repeat("x", 65537) },
		"a bad due date":            func(e *TaskEnvelope) { e.Task.Due = ptrTo("18-12-2026") },
		"a repeat without due":      func(e *TaskEnvelope) { e.Task.Due = nil },
		"a step id that is no UUID": func(e *TaskEnvelope) { e.Task.Steps[0].ID = "1" },
		"101 steps": func(e *TaskEnvelope) {
			for i := 0; i < 101; i++ {
				e.Task.Steps = append(e.Task.Steps, TaskStep{ID: "018f4d2b-9f21-7890-abcd-ef01234567b3", Title: "x"})
			}
		},
		"changed_by on another Domain": func(e *TaskEnvelope) { e.Task.ChangedBy = "carol@other.test" },
		"history not from the owner": func(e *TaskEnvelope) {
			e.History = true
			e.TaskList.Owner.Email = "alice@other.test"
		},
		"a bad revision id":  func(e *TaskEnvelope) { e.Task.RevisionID = "x" },
		"an unknown status":  func(e *TaskEnvelope) { e.Task.Status = "archived" },
		"a repeat every 0":   func(e *TaskEnvelope) { e.Task.Repeat.Every = 0 },
		"an unknown unit":    func(e *TaskEnvelope) { e.Task.Repeat.Unit = "hour" },
		"an unknown weekday": func(e *TaskEnvelope) { e.Task.Repeat.Weekdays = []string{"xx"} },
		"a category twice":   func(e *TaskEnvelope) { e.Task.Categories = []string{"Work", "work"} },
		"an empty category":  func(e *TaskEnvelope) { e.Task.Categories = []string{""} },
		"a padded category":  func(e *TaskEnvelope) { e.Task.Categories = []string{" Work"} },
		"a long category":    func(e *TaskEnvelope) { e.Task.Categories = []string{strings.Repeat("x", 256)} },
		"26 categories": func(e *TaskEnvelope) {
			for i := 0; i < 26; i++ {
				e.Task.Categories = append(e.Task.Categories, fmt.Sprint("c", i))
			}
		},
		"an assignee that is no address": func(e *TaskEnvelope) { e.Task.Assignee = "bob" },
	}
	for name, change := range tasks {
		e := validTask()
		task := *e.Task
		task.Steps = slices.Clone(task.Steps)
		rep := *task.Repeat
		task.Repeat = &rep
		e.Task = &task
		change(&e)
		if r := e.Validate(); r == nil {
			t.Errorf("task with %s was accepted", name)
		}
	}
	labelled := validTask()
	labelled.Task.Categories = []string{"Red category", "Shopping"}
	labelled.Task.Assignee = "alice@peer.test"
	if r := labelled.Validate(); r != nil {
		t.Errorf("a task with categories and an assignee: %v", r)
	}
	history := validTask()
	history.History = true
	history.Task.ChangedBy = "carol@other.test"
	if r := history.Validate(); r != nil {
		t.Errorf("history by a member on another Domain, from the owner's: %v", r)
	}
	leaves := map[string]func(*TaskLeaveEnvelope){
		"no leave":                   func(e *TaskLeaveEnvelope) { e.Leave = nil },
		"a member on another Domain": func(e *TaskLeaveEnvelope) { e.Leave.MemberEmail = "pete@other.test" },
		"recipients but the owner":   func(e *TaskLeaveEnvelope) { e.Recipients = []string{"bob@example.test"} },
	}
	for name, change := range leaves {
		e := validLeave()
		leave := *e.Leave
		e.Leave = &leave
		change(&e)
		if r := e.Validate(); r == nil {
			t.Errorf("leave with %s was accepted", name)
		}
	}

	// A member of repeat RFC 16.3 does not know is refused, not ignored.
	raw, _ := json.Marshal(validTask())
	raw = []byte(strings.Replace(string(raw), `"unit":"week"`, `"unit":"week","by_set_pos":[-1]`, 1))
	var e TaskEnvelope
	if err := json.Unmarshal(raw, &e); err == nil {
		t.Error("an unknown member of repeat was read")
	}
}

func ptrTo[T any](v T) *T { return &v }

// recordingTasks keeps what the inbound endpoint and the outbox ask of the
// tasks domain.
type recordingTasks struct {
	lists   []TaskListInbound
	tasks   []TaskInbound
	leaves  []TaskLeaveInbound
	bounces []TaskListBounce
	refuse  []string
	err     error
}

func (c *recordingTasks) DeliverTaskList(ctx context.Context, in TaskListInbound) (int, []string, error) {
	if c.err != nil {
		return 0, nil, c.err
	}
	c.lists = append(c.lists, in)
	return len(in.Recipients) - len(c.refuse), c.refuse, nil
}
func (c *recordingTasks) UndeliveredTaskList(ctx context.Context, in TaskListInbound) ([]string, error) {
	return c.refuse, nil
}
func (c *recordingTasks) ReceiveTask(ctx context.Context, in TaskInbound) error {
	if c.err != nil {
		return c.err
	}
	c.tasks = append(c.tasks, in)
	return nil
}
func (c *recordingTasks) ReceiveTaskLeave(ctx context.Context, in TaskLeaveInbound) error {
	c.leaves = append(c.leaves, in)
	return c.err
}
func (c *recordingTasks) TaskListUndelivered(ctx context.Context, b TaskListBounce) error {
	c.bounces = append(c.bounces, b)
	return nil
}

// A Domain advertises tasks, and 0.3, only with the tasks domain attached
// and not turned off, and a peer's advertisement is remembered with its
// descriptor (RFC 16.1).
func TestTasksAreAdvertisedAndRemembered(t *testing.T) {
	db := storetest.Open(t)
	ctx := context.Background()
	s := newStoreService(t, db)
	if d, _ := s.DescriptorFor("example.test"); d.Tasks || !slices.Equal(d.Versions, []string{Version}) {
		t.Errorf("without tasks: %+v", d)
	}
	if ok, err := s.Tasks(ctx, "peer.test"); ok || err != nil {
		t.Errorf("a Server without tasks reaches a peer's: %v, %v", ok, err)
	}
	s.AttachTasks(&recordingTasks{})
	if d, _ := s.DescriptorFor("example.test"); !d.Tasks || d.Calendar || !slices.Equal(d.Versions, []string{Version, ChatVersion}) {
		t.Errorf("with tasks: %+v", d)
	}
	peer := &Descriptor{Domain: "peer.test", PublicKey: EncodePublicKey(make([]byte, 32)),
		Versions: []string{Version, ChatVersion}, Tasks: true}
	if err := s.storePeer(ctx, peer); err != nil {
		t.Fatal(err)
	}
	cached, _, _, err := s.cachedPeer(ctx, "peer.test")
	if err != nil || !cached.Tasks {
		t.Errorf("the cached descriptor forgot tasks: %+v, %v", cached, err)
	}
	if ok, err := s.Tasks(ctx, "peer.test"); err != nil || !ok {
		t.Errorf("Tasks(peer.test) = %v, %v", ok, err)
	}

	off := newStoreService(t, storetest.Open(t))
	no := false
	off.cfg.Tasks = &no
	off.AttachTasks(&recordingTasks{})
	if d, _ := off.DescriptorFor("example.test"); d.Tasks {
		t.Errorf("with tasks turned off: %+v", d)
	}
	raw, _ := json.Marshal(validTaskList())
	if _, r := off.receiveTasks(ctx, &Request{Sender: "peer.test", Destination: "example.test", Body: raw}, KindTaskList); r == nil ||
		r.Code != ErrUnsupportedKind {
		t.Errorf("a Server with tasks off took a list: %v", r)
	}
}

func taskRequest(t *testing.T, e any) *Request {
	t.Helper()
	body, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return &Request{Sender: "peer.test", Destination: "example.test", Version: ChatVersion, Body: body}
}

// Authenticated envelopes reach the tasks domain once, and its refusals go
// back with the status and code RFC 16 gives them. A refusal the sender
// should retry is not recorded as accepted.
func TestInboundTasks(t *testing.T) {
	db := storetest.Open(t)
	ctx := context.Background()
	s := newStoreService(t, db)
	c := &recordingTasks{}
	s.AttachTasks(c)

	l := validTaskList()
	l.TaskList.Owner.Email = "Alice@peer.test"
	if a, r := s.receiveTasks(ctx, taskRequest(t, l), KindTaskList); r != nil || a.EnvelopeID != l.EnvelopeID || len(c.lists) != 1 ||
		c.lists[0].TaskList.Owner.Email != "alice@peer.test" {
		t.Fatalf("list = %+v, %v, %+v", a, r, c.lists)
	}
	if _, r := s.receiveTasks(ctx, taskRequest(t, l), KindTaskList); r != nil || len(c.lists) != 1 {
		t.Errorf("a replay was delivered again: %v", r)
	}
	forged := validTaskList()
	forged.EnvelopeID = "018f4d2b-9f21-7890-abcd-ef01234567a2"
	forged.OriginDomain = "other.test"
	forged.TaskList.Owner.Email = "alice@other.test"
	forged.TaskList.Members = []string{"alice@other.test", "bob@example.test"}
	if _, r := s.receiveTasks(ctx, taskRequest(t, forged), KindTaskList); r == nil || r.Code != ErrSenderMismatch {
		t.Errorf("a list from a Domain that is not the owner's: %v", r)
	}
	c.err = ErrWrongOwner
	mismatch := validTaskList()
	mismatch.EnvelopeID = "018f4d2b-9f21-7890-abcd-ef01234567a3"
	if _, r := s.receiveTasks(ctx, taskRequest(t, mismatch), KindTaskList); r == nil || r.Status != 400 || r.Code != ErrOwnerMismatch {
		t.Errorf("a list held under another owner: %v", r)
	}

	c.err = nil
	tk := validTask()
	tk.Task.ChangedAt = "2026-12-17T10:01:00Z"
	if _, r := s.receiveTasks(ctx, taskRequest(t, tk), KindTask); r != nil || len(c.tasks) != 1 ||
		c.tasks[0].Task.ChangedAt != "2026-12-17T10:01:00.000Z" || c.tasks[0].ListRevision != 2 {
		t.Fatalf("task = %v, %+v", r, c.tasks)
	}
	for i, refusal := range []struct {
		err    error
		status int
		code   string
	}{
		{ErrNotMember, http.StatusTooEarly, ErrNotAMember},
		{ErrListGone, http.StatusGone, ErrListDeleted},
		{ErrWrongOwner, 400, ErrOwnerMismatch},
		{ErrBadTask, 400, ErrSchemaViolation},
	} {
		c.err = refusal.err
		e := validTask()
		e.EnvelopeID = "018f4d2b-9f21-7890-abcd-ef01234567e" + string(rune('0'+i))
		_, r := s.receiveTasks(ctx, taskRequest(t, e), KindTask)
		if r == nil || r.Status != refusal.status || r.Code != refusal.code {
			t.Errorf("%v gave %v, want %d %s", refusal.err, r, refusal.status, refusal.code)
		}
		if seen, _ := s.alreadyAccepted(ctx, "peer.test", e.EnvelopeID); seen {
			t.Errorf("a task refused with %s was recorded as accepted", refusal.code)
		}
	}

	c.err = nil
	lv := validLeave()
	if _, r := s.receiveTasks(ctx, taskRequest(t, lv), KindTaskListLeave); r != nil || len(c.leaves) != 1 ||
		c.leaves[0].MemberEmail != "pete@peer.test" || c.leaves[0].LeftAt.IsZero() {
		t.Errorf("leave = %v, %+v", r, c.leaves)
	}
	other := validLeave()
	other.EnvelopeID = "018f4d2b-9f21-7890-abcd-ef01234567c1"
	if _, r := s.receiveTasks(ctx, &Request{Sender: "other.test", Destination: "example.test", Body: mustJSON(t, other)},
		KindTaskListLeave); r == nil || r.Code != ErrSenderMismatch {
		t.Errorf("a leave from another Domain: %v", r)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func taskOut(revisionID string) TaskOutbound {
	e := validTask()
	task := *e.Task
	task.RevisionID = revisionID
	task.ChangedBy, task.CreatedBy = "alice@example.test", "alice@example.test"
	return TaskOutbound{PeerDomain: "peer.test", OriginDomain: "example.test", ListFedID: e.TaskList.FederationID,
		OwnerEmail: "alice@example.test", ListRevision: 2, Task: task, Recipients: []string{"bob@peer.test"}, RelatedID: 9}
}

// A queued task revision is dropped by a later one of the same task for
// the same peer and recipients, waiting or owed; one for other recipients,
// or a list revision still waiting, is sent too (RFC 16.2, 16.6). What is
// written is valid.
func TestEnqueuedTasksSupersedeEachOther(t *testing.T) {
	db := storetest.Open(t)
	ctx := context.Background()
	s := newStoreService(t, db)
	enqueue := func(fn func(tx *sql.Tx) error) {
		t.Helper()
		if err := db.Tx(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	enqueue(func(tx *sql.Tx) error { return s.EnqueueTask(ctx, tx, taskOut("018f4d2b-9f21-7890-abcd-ef01234567d1")) })
	enqueue(func(tx *sql.Tx) error { return s.EnqueueTask(ctx, tx, taskOut("018f4d2b-9f21-7890-abcd-ef01234567d2")) })
	carol := taskOut("018f4d2b-9f21-7890-abcd-ef01234567d3")
	carol.Recipients = []string{"carol@peer.test"}
	enqueue(func(tx *sql.Tx) error { return s.EnqueueTask(ctx, tx, carol) })

	list := validTaskList()
	list.TaskList.Owner.Email = "alice@example.test"
	list.TaskList.Members = []string{"alice@example.test", "bob@peer.test"}
	out := TaskListOutbound{PeerDomain: "peer.test", OriginDomain: "example.test", TaskList: list.TaskList,
		Recipients: []string{"bob@peer.test"}, RelatedID: 4}
	enqueue(func(tx *sql.Tx) error { return s.EnqueueTaskList(ctx, tx, out) })
	out.TaskList.Revision = 3
	enqueue(func(tx *sql.Tx) error { return s.EnqueueTaskList(ctx, tx, out) })
	enqueue(func(tx *sql.Tx) error {
		return s.EnqueueTaskLeave(ctx, tx, TaskLeaveOutbound{PeerDomain: "peer.test", OriginDomain: "example.test",
			ListFedID: list.TaskList.FederationID, OwnerEmail: "pete@peer.test", MemberEmail: "alice@example.test",
			LeftAt: time.Now(), RelatedID: 5})
	})

	rows, err := db.QueryContext(ctx, `SELECT "kind", "status", "body" FROM "federation_outbox" ORDER BY "id"`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var statuses []string
	for rows.Next() {
		var kind, status, body string
		if err := rows.Scan(&kind, &status, &body); err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, kind+"/"+status)
		var r *Rejection
		switch kind {
		case KindTask:
			var e TaskEnvelope
			json.Unmarshal([]byte(body), &e)
			r = e.Validate()
		case KindTaskList:
			var e TaskListEnvelope
			json.Unmarshal([]byte(body), &e)
			r = e.Validate()
		case KindTaskListLeave:
			var e TaskLeaveEnvelope
			json.Unmarshal([]byte(body), &e)
			r = e.Validate()
		}
		if r != nil {
			t.Errorf("an enqueued %s is invalid: %v\n%s", kind, r, body)
		}
	}
	want := []string{"task/superseded", "task/pending", "task/pending", "task_list/pending", "task_list/pending",
		"task_list_leave/pending"}
	if !slices.Equal(statuses, want) {
		t.Errorf("outbox = %v\nwant     %v", statuses, want)
	}
}

// A list revision's outcome reaches the tasks domain: refused members and a
// Domain without tasks are dropped, a timeout promises a resend; a task
// refused as list_deleted fails for good and is not bounced (RFC 16.2).
func TestTaskOutcomesReachTheTasksDomain(t *testing.T) {
	db := storetest.Open(t)
	ctx := context.Background()
	s := newStoreService(t, db)
	c := &recordingTasks{}
	s.AttachTasks(c)
	list := validTaskList()
	list.TaskList.Owner.Email = "alice@example.test"
	list.TaskList.Members = []string{"alice@example.test", "bob@peer.test", "carol@peer.test"}
	list.TaskList.Removed = []string{"dave@peer.test"}
	out := TaskListOutbound{PeerDomain: "peer.test", OriginDomain: "example.test", TaskList: list.TaskList,
		Recipients: []string{"bob@peer.test", "carol@peer.test", "dave@peer.test"}, RelatedID: 4}
	if err := db.Tx(ctx, func(tx *sql.Tx) error { return s.EnqueueTaskList(ctx, tx, out) }); err != nil {
		t.Fatal(err)
	}
	rows, _ := s.claim(ctx, "peer.test", 10, false)
	if len(rows) != 1 || rows[0].Kind != KindTaskList || rows[0].RelatedID != 4 {
		t.Fatalf("claimed %+v", rows)
	}
	s.afterTaskAttempt(ctx, rows[0], 202, "", []Refusal{
		{Address: "carol@peer.test", Error: ErrUnknownRecipient},
		{Address: "dave@peer.test", Error: ErrUnknownRecipient},
	}, false, false)
	if len(c.bounces) != 1 || !c.bounces[0].Refused || !slices.Equal(c.bounces[0].Recipients, []string{"carol@peer.test"}) ||
		c.bounces[0].GTaskListID != 4 || c.bounces[0].Name != "Groceries" {
		t.Errorf("refusals = %+v; want carol only, dave was removed", c.bounces)
	}
	s.afterTaskAttempt(ctx, rows[0], 400, ErrUnsupportedKind, nil, true, false)
	if b := c.bounces[len(c.bounces)-1]; !b.Unreachable || !slices.Equal(b.Recipients, []string{"bob@peer.test", "carol@peer.test"}) {
		t.Errorf("a Domain without tasks = %+v", b)
	}
	s.afterTaskAttempt(ctx, rows[0], 0, "timed_out", nil, false, true)
	if b := c.bounces[len(c.bounces)-1]; !b.Backfill || len(b.Recipients) != 3 {
		t.Errorf("a timeout = %+v", b)
	}
	before := len(c.bounces)

	if err := db.Tx(ctx, func(tx *sql.Tx) error { return s.EnqueueTask(ctx, tx, taskOut("018f4d2b-9f21-7890-abcd-ef01234567d4")) }); err != nil {
		t.Fatal(err)
	}
	rows, _ = s.claim(ctx, "peer.test", 10, false)
	if !isPermanent(http.StatusGone) {
		t.Error("410 is retried")
	}
	s.fail(ctx, rows[0], http.StatusGone, ErrListDeleted)
	if len(c.bounces) != before {
		t.Errorf("a task refused as list_deleted bounced: %+v", c.bounces[before:])
	}
	if n, _ := store.SelectInt(ctx, db, `SELECT COUNT(*) FROM "federation_outbox" WHERE "status" = 'permanent_failure'`); n != 1 {
		t.Errorf("%d failed rows, want the task", n)
	}
}
