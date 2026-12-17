package task

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/103mail/webmail-server/internal/federation"
	"github.com/103mail/webmail-server/internal/store"
	"github.com/103mail/webmail-server/internal/store/storetest"
)

// Against a real database: SQLite by default, PostgreSQL when
// WEBMAIL_TEST_POSTGRES_DSN is set (ADR 19).

// person is an account with one mailbox and one address.
type person struct {
	email                 string
	customerID, mailboxID int64
}

func newPerson(t *testing.T, db *store.DB, email, name string) person {
	t.Helper()
	ctx := context.Background()
	insert := func(query string, args ...any) int64 {
		id, err := store.Insert(ctx, db, query, args...)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return id
	}
	p := person{email: email}
	p.customerID = insert(`INSERT INTO "customer" ("name") VALUES (?)`, name)
	p.mailboxID = insert(`INSERT INTO "mailbox" ("customer_id", "name", "color") VALUES (?,?,?)`, p.customerID, name, "red")
	alias := insert(`INSERT INTO "alias" ("customer_id", "email", "name", "mailbox_id") VALUES (?,?,?,?)`,
		p.customerID, email, name, p.mailboxID)
	if _, err := db.ExecContext(ctx, `UPDATE "mailbox" SET "default_alias_id" = ? WHERE "id" = ?`, alias, p.mailboxID); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeFederator hosts one DNS domain and records what would be sent. A
// Domain whose name starts with notasks does not do tasks, and nowhere.test
// cannot be discovered.
type fakeFederator struct {
	local  string
	lists  []federation.TaskListOutbound
	tasks  []federation.TaskOutbound
	leaves []federation.TaskLeaveOutbound
}

func (f *fakeFederator) IsLocal(domain string) bool { return domain == f.local }
func (f *fakeFederator) OriginFor(address string) (*federation.LocalDomain, bool) {
	if domain := federation.DomainOf(address); f.IsLocal(domain) {
		return &federation.LocalDomain{Domain: domain}, true
	}
	return nil, false
}
func (f *fakeFederator) Tasks(ctx context.Context, domain string) (bool, error) {
	if domain == "nowhere.test" {
		return false, errors.New("no descriptor")
	}
	return !strings.HasPrefix(domain, "notasks"), nil
}
func (f *fakeFederator) EnqueueTaskList(ctx context.Context, tx *sql.Tx, out federation.TaskListOutbound) error {
	f.lists = append(f.lists, out)
	return nil
}
func (f *fakeFederator) EnqueueTask(ctx context.Context, tx *sql.Tx, out federation.TaskOutbound) error {
	f.tasks = append(f.tasks, out)
	return nil
}
func (f *fakeFederator) EnqueueTaskLeave(ctx context.Context, tx *sql.Tx, out federation.TaskLeaveOutbound) error {
	f.leaves = append(f.leaves, out)
	return nil
}

type notice struct{ recipient, subject, body string }

type recordingNotices struct{ sent []notice }

func (n *recordingNotices) Notice(ctx context.Context, origin, recipient, subject, body string) error {
	n.sent = append(n.sent, notice{recipient, subject, body})
	return nil
}

// node is one Domain: its own database, tasks domain and outbox.
type node struct {
	t       *testing.T
	db      *store.DB
	svc     *Service
	fed     *fakeFederator
	notices *recordingNotices
	now     *time.Time
}

// newNode is a Domain hosting domain, or a Server without federation when
// domain is empty. Every node of a test shares one clock.
func newNode(t *testing.T, domain string, now *time.Time) *node {
	db := storetest.Open(t)
	db.Clock = func() time.Time { return *now }
	n := &node{t: t, db: db, svc: New(db), notices: &recordingNotices{}, now: now}
	n.svc.NotifyBy(n.notices)
	if domain != "" {
		n.fed = &fakeFederator{local: domain}
		n.svc.Federate(n.fed)
	}
	return n
}

// envelopes are what a node has queued since the last flush.
type envelopes struct {
	lists  []federation.TaskListOutbound
	tasks  []federation.TaskOutbound
	leaves []federation.TaskLeaveOutbound
}

// take empties a node's outbox, checking every envelope against RFC 16 as a
// Destination would.
func (n *node) take() envelopes {
	n.t.Helper()
	out := envelopes{lists: n.fed.lists, tasks: n.fed.tasks, leaves: n.fed.leaves}
	n.fed.lists, n.fed.tasks, n.fed.leaves = nil, nil, nil
	sent := federation.FormatTimestamp(*n.now)
	for _, l := range out.lists {
		e := federation.TaskListEnvelope{Version: federation.ChatVersion, Kind: federation.KindTaskList,
			EnvelopeID: "018f4d2b-9f21-7890-abcd-ef01234567e0", OriginDomain: l.OriginDomain, OriginSentAt: sent,
			TaskList: l.TaskList, Recipients: l.Recipients}
		if r := e.Validate(); r != nil {
			n.t.Errorf("queued an invalid list: %v\n%+v", r, l)
		}
	}
	for _, tk := range out.tasks {
		task := tk.Task
		e := federation.TaskEnvelope{Version: federation.ChatVersion, Kind: federation.KindTask,
			EnvelopeID: "018f4d2b-9f21-7890-abcd-ef01234567e0", OriginDomain: tk.OriginDomain, OriginSentAt: sent,
			TaskList: federation.TaskListRef{FederationID: tk.ListFedID, Owner: federation.Organizer{Email: tk.OwnerEmail},
				Revision: tk.ListRevision}, Task: &task, History: tk.History, Recipients: tk.Recipients}
		if r := e.Validate(); r != nil {
			n.t.Errorf("queued an invalid task: %v\n%+v", r, tk)
		}
	}
	for _, lv := range out.leaves {
		e := federation.TaskLeaveEnvelope{Version: federation.ChatVersion, Kind: federation.KindTaskListLeave,
			EnvelopeID: "018f4d2b-9f21-7890-abcd-ef01234567e0", OriginDomain: lv.OriginDomain, OriginSentAt: sent,
			TaskList:   federation.TaskListRef{FederationID: lv.ListFedID, Owner: federation.Organizer{Email: lv.OwnerEmail}},
			Leave:      &federation.TaskLeave{MemberEmail: lv.MemberEmail, LeftAt: federation.FormatTimestamp(lv.LeftAt)},
			Recipients: []string{lv.OwnerEmail}}
		if r := e.Validate(); r != nil {
			n.t.Errorf("queued an invalid leave: %v\n%+v", r, lv)
		}
	}
	return out
}

// deliverList hands a list envelope to the node it is for.
func (n *node) deliverList(out federation.TaskListOutbound) (int, []string, error) {
	return n.svc.DeliverTaskList(context.Background(), federation.TaskListInbound{
		OriginDomain: out.OriginDomain, TaskList: out.TaskList, Recipients: out.Recipients})
}

func (n *node) deliverTask(out federation.TaskOutbound) error {
	return n.svc.ReceiveTask(context.Background(), federation.TaskInbound{
		OriginDomain: out.OriginDomain, ListFedID: out.ListFedID, OwnerEmail: out.OwnerEmail,
		ListRevision: out.ListRevision, Task: out.Task, History: out.History, Recipients: out.Recipients})
}

func (n *node) deliverLeave(out federation.TaskLeaveOutbound) error {
	return n.svc.ReceiveTaskLeave(context.Background(), federation.TaskLeaveInbound{
		OriginDomain: out.OriginDomain, ListFedID: out.ListFedID, OwnerEmail: out.OwnerEmail,
		MemberEmail: out.MemberEmail, LeftAt: out.LeftAt})
}

// flush delivers everything queued on each node to the nodes it is for,
// until nothing is left, and fails on any refusal.
func flush(t *testing.T, nodes map[string]*node) {
	t.Helper()
	for round := 0; round < 10; round++ {
		moved := false
		for _, from := range nodes {
			e := from.take()
			for _, l := range e.lists {
				moved = true
				if _, _, err := nodes[l.PeerDomain].deliverList(l); err != nil {
					t.Fatalf("deliver list to %s: %v", l.PeerDomain, err)
				}
			}
			for _, tk := range e.tasks {
				moved = true
				if err := nodes[tk.PeerDomain].deliverTask(tk); err != nil {
					t.Fatalf("deliver task to %s: %v", tk.PeerDomain, err)
				}
			}
			for _, lv := range e.leaves {
				moved = true
				if err := nodes[lv.PeerDomain].deliverLeave(lv); err != nil {
					t.Fatalf("deliver leave to %s: %v", lv.PeerDomain, err)
				}
			}
		}
		if !moved {
			return
		}
	}
	t.Fatal("the nodes kept sending each other envelopes")
}

func ptr[T any](v T) *T { return &v }

func title(v string) TaskInput { return TaskInput{Title: &v} }

// listNamed finds a person's list by name.
func listNamed(t *testing.T, svc *Service, p person, name string) *TaskList {
	t.Helper()
	lists, err := svc.ListLists(context.Background(), p.customerID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range lists {
		if lists[i].Name == name {
			return &lists[i]
		}
	}
	return nil
}

// tasksIn lists the tasks a person sees in their list by that name, by
// title in order.
func tasksIn(t *testing.T, svc *Service, p person, list string) []Task {
	t.Helper()
	l := listNamed(t, svc, p, list)
	if l == nil {
		return nil
	}
	tasks, err := svc.ListTasks(context.Background(), p.customerID, []int64{l.ListID})
	if err != nil {
		t.Fatal(err)
	}
	return tasks
}

func titles(tasks []Task) []string {
	out := []string{}
	for _, tk := range tasks {
		out = append(out, tk.Title)
	}
	return out
}

func taskTitled(tasks []Task, title string) *Task {
	for i := range tasks {
		if tasks[i].Title == title {
			return &tasks[i]
		}
	}
	return nil
}

func emails(members []Member) []string {
	out := []string{}
	for _, m := range members {
		out = append(out, m.Email)
	}
	return out
}
