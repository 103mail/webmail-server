package task

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/103mail/webmail-server/internal/federation"
)

// twoDomains is Alice on a.test, who owns lists, and Bob on b.test.
type twoDomains struct {
	a, b       *node
	alice, bob person
	nodes      map[string]*node
	now        *time.Time
}

func newTwoDomains(t *testing.T) *twoDomains {
	now := start
	d := &twoDomains{now: &now}
	d.a, d.b = newNode(t, "a.test", &now), newNode(t, "b.test", &now)
	d.alice = newPerson(t, d.a.db, "alice@a.test", "Alice")
	d.bob = newPerson(t, d.b.db, "bob@b.test", "Bob")
	d.nodes = map[string]*node{"a.test": d.a, "b.test": d.b}
	return d
}

// shared is a list Alice owns and has shared with Bob, delivered.
func (d *twoDomains) shared(t *testing.T, name string) (*TaskList, *TaskList) {
	t.Helper()
	ctx := context.Background()
	list, err := d.a.svc.CreateList(ctx, d.alice.customerID, d.alice.mailboxID, NewList{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if e := d.a.take(); len(e.lists) != 0 {
		t.Errorf("a list nobody else is a member of was sent: %+v", e.lists)
	}
	added, _, err := d.a.svc.AddMember(ctx, d.alice.customerID, list.ListID, d.bob.email)
	if err != nil || !added {
		t.Fatalf("AddMember = %v, %v", added, err)
	}
	flush(t, d.nodes)
	bobs := listNamed(t, d.b.svc, d.bob, name)
	if bobs == nil {
		t.Fatalf("Bob did not get %s", name)
	}
	return list, bobs
}

// A list shared across Domains: Bob gets it with its tasks as history,
// changes from both sides reach the other, and renames, removal and
// deletion come from the owner's Domain only.
func TestSharingAcrossDomains(t *testing.T) {
	d := newTwoDomains(t)
	ctx := context.Background()
	list, _ := d.a.svc.CreateList(ctx, d.alice.customerID, d.alice.mailboxID, NewList{Name: "Groceries"})
	d.a.svc.CreateTask(ctx, d.alice.customerID, list.ListID, title("Milk"))
	done, _ := d.a.svc.CreateTask(ctx, d.alice.customerID, list.ListID, TaskInput{Title: ptr("Eggs"), IsDone: ptr(true)})
	gone, _ := d.a.svc.CreateTask(ctx, d.alice.customerID, list.ListID, title("Gone"))
	d.a.svc.DeleteTask(ctx, d.alice.customerID, gone.TaskID)
	if e := d.a.take(); len(e.tasks)+len(e.lists) != 0 {
		t.Fatalf("an unshared list sent %+v", e)
	}

	if _, _, err := d.a.svc.AddMember(ctx, d.alice.customerID, list.ListID, d.bob.email); err != nil {
		t.Fatal(err)
	}
	e := d.a.take()
	if len(e.lists) != 1 || e.lists[0].PeerDomain != "b.test" || !slices.Equal(e.lists[0].Recipients, []string{d.bob.email}) ||
		e.lists[0].TaskList.Revision != 2 || e.lists[0].OriginDomain != "a.test" {
		t.Fatalf("the list sent = %+v", e.lists)
	}
	if len(e.tasks) != 2 || !e.tasks[0].History || !slices.Equal(e.tasks[0].Recipients, []string{d.bob.email}) {
		t.Fatalf("history sent = %+v; want Milk and Eggs, not the deleted one", e.tasks)
	}
	for _, l := range e.lists {
		d.b.deliverList(l)
	}
	for _, tk := range e.tasks {
		if err := d.b.deliverTask(tk); err != nil {
			t.Fatal(err)
		}
	}
	got := tasksIn(t, d.b.svc, d.bob, "Groceries")
	if !slices.Equal(titles(got), []string{"Milk", "Eggs"}) || !taskTitled(got, "Eggs").IsDone ||
		got[0].FederationID == "" || got[1].FederationID != done.FederationID {
		t.Fatalf("Bob sees %+v", got)
	}
	bobList := listNamed(t, d.b.svc, d.bob, "Groceries")
	if bobList.IsOwner || bobList.OwnerEmail != d.alice.email || !slices.Equal(emails(bobList.Members), []string{d.alice.email, d.bob.email}) {
		t.Errorf("Bob's list = %+v", bobList)
	}

	// Bob's change goes to a.test, from b.test.
	*d.now = d.now.Add(time.Minute)
	milk := taskTitled(got, "Milk")
	if _, err := d.b.svc.UpdateTask(ctx, d.bob.customerID, milk.TaskID, TaskInput{Title: ptr("Oat milk")}); err != nil {
		t.Fatal(err)
	}
	e = d.b.take()
	if len(e.tasks) != 1 || e.tasks[0].PeerDomain != "a.test" || e.tasks[0].OriginDomain != "b.test" ||
		!slices.Equal(e.tasks[0].Recipients, []string{d.alice.email}) || e.tasks[0].History || e.tasks[0].ListRevision != 2 {
		t.Fatalf("Bob's change sent = %+v", e.tasks)
	}
	if err := d.a.deliverTask(e.tasks[0]); err != nil {
		t.Fatal(err)
	}
	if err := d.a.deliverTask(e.tasks[0]); err != nil {
		t.Errorf("the same revision twice: %v", err)
	}
	if got := titles(tasksIn(t, d.a.svc, d.alice, "Groceries")); !slices.Equal(got, []string{"Oat milk", "Eggs"}) {
		t.Errorf("Alice sees %v", got)
	}
	// Bob's new task, too.
	d.b.svc.CreateTask(ctx, d.bob.customerID, bobList.ListID, title("Bread"))
	flush(t, d.nodes)
	if got := titles(tasksIn(t, d.a.svc, d.alice, "Groceries")); !slices.Equal(got, []string{"Oat milk", "Eggs", "Bread"}) {
		t.Errorf("Alice sees %v", got)
	}

	// Bob cannot rename; Alice can, and Bob sees it.
	if _, err := d.b.svc.UpdateList(ctx, d.bob.customerID, bobList.ListID, ListChange{Name: ptr("x")}); !errors.Is(err, ErrNotOwner) {
		t.Errorf("Bob renaming: %v", err)
	}
	d.a.svc.UpdateList(ctx, d.alice.customerID, list.ListID, ListChange{Name: ptr("Shopping")})
	flush(t, d.nodes)
	if listNamed(t, d.b.svc, d.bob, "Shopping") == nil {
		t.Error("Bob did not see the rename")
	}

	// Removed, Bob loses the list, and a change he made before he knew is
	// accepted at a.test and changes nothing (RFC 16.6).
	stale := taskTitled(tasksIn(t, d.b.svc, d.bob, "Shopping"), "Bread")
	d.a.svc.RemoveMember(ctx, d.alice.customerID, list.ListID, d.bob.email)
	removal := d.a.take()
	if len(removal.lists) != 1 || !slices.Equal(removal.lists[0].TaskList.Removed, []string{d.bob.email}) ||
		!slices.Equal(removal.lists[0].Recipients, []string{d.bob.email}) {
		t.Fatalf("the removal sent = %+v", removal.lists)
	}
	d.b.svc.UpdateTask(ctx, d.bob.customerID, stale.TaskID, title("Rye bread"))
	late := d.b.take()
	if err := d.a.deliverTask(late.tasks[0]); err != nil {
		t.Errorf("a change from a removed member: %v", err)
	}
	d.b.deliverList(removal.lists[0])
	if l := listNamed(t, d.b.svc, d.bob, "Shopping"); l != nil {
		t.Errorf("Bob still has the list: %+v", l)
	}
	if got := titles(tasksIn(t, d.a.svc, d.alice, "Shopping")); slices.Contains(got, "Rye bread") {
		t.Errorf("the removed member's change shows: %v", got)
	}

	// Added again, then deleted for everyone.
	d.a.svc.AddMember(ctx, d.alice.customerID, list.ListID, d.bob.email)
	flush(t, d.nodes)
	if l := listNamed(t, d.b.svc, d.bob, "Shopping"); l == nil {
		t.Fatal("Bob added again does not have the list")
	}
	d.a.svc.DeleteList(ctx, d.alice.customerID, list.ListID)
	flush(t, d.nodes)
	if lists, _ := d.b.svc.ListLists(ctx, d.bob.customerID); len(lists) != 0 {
		t.Errorf("Bob still has %+v", lists)
	}
}

// Two members change one task at about the same time. Whatever order the
// revisions reach each Domain in, both show the same winner: the later
// changedAt, then the higher revision id (RFC 16.4). A deletion wins over
// any change, in any order.
func TestConcurrentChangesConverge(t *testing.T) {
	for _, order := range []string{"a first", "b first"} {
		t.Run(order, func(t *testing.T) {
			d := newTwoDomains(t)
			ctx := context.Background()
			list, _ := d.shared(t, "Groceries")
			milk, _ := d.a.svc.CreateTask(ctx, d.alice.customerID, list.ListID, title("Milk"))
			flush(t, d.nodes)
			bobMilk := taskTitled(tasksIn(t, d.b.svc, d.bob, "Groceries"), "Milk")

			deliver := func(e envelopes, to *node) {
				for _, tk := range e.tasks {
					if err := to.deliverTask(tk); err != nil {
						t.Fatal(err)
					}
				}
			}
			exchange := func() {
				ea, eb := d.a.take(), d.b.take()
				if order == "a first" {
					deliver(ea, d.b)
					deliver(eb, d.a)
				} else {
					deliver(eb, d.a)
					deliver(ea, d.b)
				}
				// Delivered again, in reverse, changes nothing.
				for i := len(eb.tasks) - 1; i >= 0; i-- {
					d.a.deliverTask(eb.tasks[i])
				}
			}
			agree := func() Task {
				atA, atB := tasksIn(t, d.a.svc, d.alice, "Groceries"), tasksIn(t, d.b.svc, d.bob, "Groceries")
				if len(atA) != 1 || len(atB) != 1 {
					t.Fatalf("a.test sees %v, b.test %v", titles(atA), titles(atB))
				}
				a, b := atA[0], atB[0]
				if a.Title != b.Title || a.ChangedAt != b.ChangedAt || a.ChangedBy != b.ChangedBy ||
					a.IsImportant != b.IsImportant || a.Note != b.Note {
					t.Errorf("the Domains disagree: %+v and %+v", a, b)
				}
				return a
			}

			// Alice's change is a second later than Bob's, though Bob's is
			// made, and arrives, later.
			*d.now = d.now.Add(10 * time.Second)
			aliceAt, bobAt := d.now.Add(-time.Second), d.now.Add(-2*time.Second)
			d.a.svc.UpdateTask(ctx, d.alice.customerID, milk.TaskID, TaskInput{Title: ptr("Alice's milk"), ChangedAt: &aliceAt})
			d.b.svc.UpdateTask(ctx, d.bob.customerID, bobMilk.TaskID, TaskInput{Title: ptr("Bob's milk"), ChangedAt: &bobAt})
			exchange()
			if w := agree(); w.Title != "Alice's milk" || w.ChangedBy != d.alice.email {
				t.Errorf("winner = %+v; want Alice's, the later one", w)
			}

			// At the same moment, to the millisecond: the higher revision
			// id wins, which is Bob's, made after Alice's.
			same := d.now.Add(-500 * time.Millisecond)
			d.a.svc.UpdateTask(ctx, d.alice.customerID, milk.TaskID, TaskInput{IsImportant: ptr(true), ChangedAt: &same})
			time.Sleep(2 * time.Millisecond)
			d.b.svc.UpdateTask(ctx, d.bob.customerID, bobMilk.TaskID, TaskInput{Note: ptr("b"), ChangedAt: &same})
			exchange()
			if w := agree(); w.ChangedBy != d.bob.email || w.Note != "b" || w.IsImportant {
				t.Errorf("winner = %+v; want Bob's, with the higher revision id", w)
			}

			// Bob deletes it; Alice changes it later still. Deleted wins
			// everywhere, whichever arrives first.
			*d.now = d.now.Add(time.Minute)
			d.b.svc.DeleteTask(ctx, d.bob.customerID, bobMilk.TaskID)
			later := d.now.Add(30 * time.Second)
			d.a.svc.UpdateTask(ctx, d.alice.customerID, milk.TaskID, TaskInput{Title: ptr("Revived"), ChangedAt: &later})
			exchange()
			if got := tasksIn(t, d.a.svc, d.alice, "Groceries"); len(got) != 0 {
				t.Errorf("a.test still shows %v", titles(got))
			}
			if got := tasksIn(t, d.b.svc, d.bob, "Groceries"); len(got) != 0 {
				t.Errorf("b.test still shows %v", titles(got))
			}
		})
	}
}

// List revisions that arrive out of order: the highest held is what shows,
// and a late one is stored and changes nothing (RFC 16.2).
func TestListRevisionsOutOfOrder(t *testing.T) {
	d := newTwoDomains(t)
	ctx := context.Background()
	list, _ := d.a.svc.CreateList(ctx, d.alice.customerID, d.alice.mailboxID, NewList{Name: "One"})
	d.a.svc.AddMember(ctx, d.alice.customerID, list.ListID, d.bob.email)
	d.a.svc.UpdateList(ctx, d.alice.customerID, list.ListID, ListChange{Name: ptr("Two")})
	d.a.svc.UpdateList(ctx, d.alice.customerID, list.ListID, ListChange{Name: ptr("Three")})
	e := d.a.take()
	if len(e.lists) != 3 {
		t.Fatalf("sent %d revisions, want 3", len(e.lists))
	}
	for _, i := range []int{2, 0, 1} {
		n, refused, err := d.b.deliverList(e.lists[i])
		if err != nil || n != 1 || len(refused) != 0 {
			t.Fatalf("deliver revision %d = %d, %v, %v", e.lists[i].TaskList.Revision, n, refused, err)
		}
	}
	lists, _ := d.b.svc.ListLists(ctx, d.bob.customerID)
	if len(lists) != 1 || lists[0].Name != "Three" || lists[0].Revision != 4 {
		t.Errorf("Bob's lists = %+v; want Three at revision 4", lists)
	}

	// A list from another owner under the same id is refused.
	forged := e.lists[2]
	forged.TaskList.Owner = federation.Organizer{Email: "mallory@b.test"}
	if _, _, err := d.b.deliverList(forged); !errors.Is(err, federation.ErrWrongOwner) {
		t.Errorf("a list under another owner: %v", err)
	}
	// Recipients without an account are refused, and counted.
	unknown := e.lists[2]
	unknown.Recipients = []string{d.bob.email, "nobody@b.test"}
	if n, refused, err := d.b.deliverList(unknown); err != nil || n != 1 || !slices.Equal(refused, []string{"nobody@b.test"}) {
		t.Errorf("unknown recipients = %d, %v, %v", n, refused, err)
	}
	if refused, err := d.b.svc.UndeliveredTaskList(ctx, federation.TaskListInbound{Recipients: unknown.Recipients}); err != nil ||
		!slices.Equal(refused, []string{"nobody@b.test"}) {
		t.Errorf("UndeliveredTaskList = %v, %v", refused, err)
	}
}

// What b.test refuses of a task, and why (RFC 16.6): a list it does not
// hold, or a member it does not know of yet, is not_a_member, to be sent
// again; another owner is owner_mismatch; a task already in another list is
// a schema violation; and a changedAt far ahead counts as now.
func TestReceivingTasks(t *testing.T) {
	d := newTwoDomains(t)
	ctx := context.Background()
	list, _ := d.shared(t, "Groceries")
	d.a.svc.CreateTask(ctx, d.alice.customerID, list.ListID, title("Milk"))
	e := d.a.take()
	if len(e.tasks) != 1 {
		t.Fatalf("sent %+v", e.tasks)
	}
	sent := e.tasks[0]

	unknownList := sent
	unknownList.ListFedID = "018f4d2b-9f21-7890-abcd-ef01234567ff"
	if err := d.b.deliverTask(unknownList); !errors.Is(err, federation.ErrNotMember) {
		t.Errorf("a list not held: %v", err)
	}
	otherOwner := sent
	otherOwner.OwnerEmail = "mallory@a.test"
	if err := d.b.deliverTask(otherOwner); !errors.Is(err, federation.ErrWrongOwner) {
		t.Errorf("another owner: %v", err)
	}
	notYet := sent
	notYet.Task.ChangedBy = "carol@a.test"
	notYet.ListRevision = 3
	if err := d.b.deliverTask(notYet); !errors.Is(err, federation.ErrNotMember) {
		t.Errorf("a member b.test does not know of yet: %v", err)
	}
	gone := notYet
	gone.ListRevision = 2
	if err := d.b.deliverTask(gone); err != nil {
		t.Errorf("a change by someone not a member: %v", err)
	}
	if got := tasksIn(t, d.b.svc, d.bob, "Groceries"); len(got) != 0 {
		t.Errorf("a change by a non-member shows: %v", titles(got))
	}
	nobody := sent
	nobody.Recipients = []string{"nobody@b.test"}
	if err := d.b.deliverTask(nobody); !errors.Is(err, federation.ErrNotMember) {
		t.Errorf("no recipient a member: %v", err)
	}

	ahead := sent
	ahead.Task.ChangedAt = federation.FormatTimestamp(d.now.Add(time.Hour))
	if err := d.b.deliverTask(ahead); err != nil {
		t.Fatal(err)
	}
	got := tasksIn(t, d.b.svc, d.bob, "Groceries")
	if len(got) != 1 || got[0].ChangedAt != "2026-12-17T10:00:00+00:00" {
		t.Errorf("a changedAt an hour ahead = %+v; want it counted as now", got)
	}

	other, _ := d.a.svc.CreateList(ctx, d.alice.customerID, d.alice.mailboxID, NewList{Name: "Other"})
	d.a.svc.AddMember(ctx, d.alice.customerID, other.ListID, d.bob.email)
	flush(t, d.nodes)
	moved := sent
	moved.ListFedID = other.FederationID
	moved.Task.RevisionID = "018f4d2b-9f21-7890-abcd-ef01234567fe"
	if err := d.b.deliverTask(moved); !errors.Is(err, federation.ErrBadTask) {
		t.Errorf("a task in two lists: %v", err)
	}

	// A list deleted at b.test refuses tasks as list_deleted.
	d.a.svc.DeleteList(ctx, d.alice.customerID, list.ListID)
	flush(t, d.nodes)
	late := sent
	late.Task.RevisionID = "018f4d2b-9f21-7890-abcd-ef01234567fd"
	if err := d.b.deliverTask(late); !errors.Is(err, federation.ErrListGone) {
		t.Errorf("a task for a deleted list: %v", err)
	}
}

// A member on another Domain leaves: their Domain tells the owner's, whose
// next revision drops them for everyone (RFC 16.5).
func TestLeavingAcrossDomains(t *testing.T) {
	d := newTwoDomains(t)
	ctx := context.Background()
	carol := newPerson(t, d.b.db, "carol@b.test", "Carol")
	list, bobList := d.shared(t, "Groceries")
	d.a.svc.AddMember(ctx, d.alice.customerID, list.ListID, carol.email)
	flush(t, d.nodes)

	if ok, err := d.b.svc.DeleteList(ctx, d.bob.customerID, bobList.ListID); err != nil || !ok {
		t.Fatalf("Bob leaving = %v, %v", ok, err)
	}
	if l := listNamed(t, d.b.svc, d.bob, "Groceries"); l != nil {
		t.Errorf("Bob still has the list: %+v", l)
	}
	e := d.b.take()
	if len(e.leaves) != 1 || e.leaves[0].PeerDomain != "a.test" || e.leaves[0].MemberEmail != d.bob.email ||
		e.leaves[0].OwnerEmail != d.alice.email {
		t.Fatalf("the leave sent = %+v", e.leaves)
	}
	if err := d.a.deliverLeave(e.leaves[0]); err != nil {
		t.Fatal(err)
	}
	if err := d.a.deliverLeave(e.leaves[0]); err != nil {
		t.Errorf("the same leave twice: %v", err)
	}
	if l := listNamed(t, d.a.svc, d.alice, "Groceries"); !slices.Equal(emails(l.Members), []string{d.alice.email, carol.email}) {
		t.Errorf("members after Bob left = %v", emails(l.Members))
	}
	flush(t, d.nodes)
	if l := listNamed(t, d.b.svc, carol, "Groceries"); l == nil || !slices.Equal(emails(l.Members), []string{d.alice.email, carol.email}) {
		t.Errorf("Carol's list = %+v", l)
	}
	if l := listNamed(t, d.b.svc, d.bob, "Groceries"); l != nil {
		t.Errorf("Bob got the list back: %+v", l)
	}
}

// Sharing with an address no list can reach adds nobody and tells the
// owner; a peer that refuses a member, or does not do tasks, makes the
// owner's Domain drop them, and the owner is told (RFC 16.1, 16.5).
func TestSharingFailures(t *testing.T) {
	d := newTwoDomains(t)
	ctx := context.Background()
	list, _ := d.a.svc.CreateList(ctx, d.alice.customerID, d.alice.mailboxID, NewList{Name: "Groceries"})
	for _, address := range []string{"x@notasks.test", "y@nowhere.test", "nobody@a.test"} {
		added, l, err := d.a.svc.AddMember(ctx, d.alice.customerID, list.ListID, address)
		if err != nil || added || l.IsShared {
			t.Errorf("sharing with %s = %v, %+v, %v", address, added, l, err)
		}
	}
	if e := d.a.take(); len(e.lists) != 0 {
		t.Errorf("sent %+v to addresses nothing can reach", e.lists)
	}
	if len(d.a.notices.sent) != 3 {
		t.Fatalf("notices = %+v", d.a.notices.sent)
	}
	for _, n := range d.a.notices.sent {
		if n.subject != "Sharing failed: Groceries" || n.recipient != d.alice.email || !strings.Contains(n.body, "Reason: unreachable") {
			t.Errorf("notice = %+v", n)
		}
	}
	d.a.notices.sent = nil

	// b.test refuses an address it has no account for.
	d.a.svc.AddMember(ctx, d.alice.customerID, list.ListID, "ghost@b.test")
	d.a.take()
	l := listNamed(t, d.a.svc, d.alice, "Groceries")
	bounce := federation.TaskListBounce{GTaskListID: gListID(t, d.a, list.ListID), ListFedID: l.FederationID, Name: "Groceries",
		Recipients: []string{"ghost@b.test"}, PeerDomain: "b.test", HTTPStatus: 400, ErrorCode: "unknown_recipient", Refused: true}
	if err := d.a.svc.TaskListUndelivered(ctx, bounce); err != nil {
		t.Fatal(err)
	}
	l = listNamed(t, d.a.svc, d.alice, "Groceries")
	if !slices.Equal(emails(l.Members), []string{d.alice.email}) || l.Revision != 3 {
		t.Errorf("after the refusal = %+v; want Alice alone, in a new revision", l)
	}
	if e := d.a.take(); len(e.lists) != 0 {
		// Nobody else is a member: nothing to tell any Domain, and the
		// refused address is not named as removed.
		t.Errorf("sent %+v", e.lists)
	}
	if len(d.a.notices.sent) != 1 || d.a.notices.sent[0].subject != "Sharing failed: Groceries" ||
		!strings.Contains(d.a.notices.sent[0].body, "Recipients: ghost@b.test") ||
		!strings.Contains(d.a.notices.sent[0].body, "Reason: unknown_recipient") {
		t.Errorf("notices = %+v", d.a.notices.sent)
	}

	// A peer that is down only gets a notice: the list goes on.
	d.a.notices.sent = nil
	d.a.svc.AddMember(ctx, d.alice.customerID, list.ListID, d.bob.email)
	d.a.take()
	backfill := bounce
	backfill.Recipients, backfill.Refused, backfill.Backfill, backfill.ErrorCode, backfill.HTTPStatus =
		[]string{d.bob.email}, false, true, "unreachable", 0
	if err := d.a.svc.TaskListUndelivered(ctx, backfill); err != nil {
		t.Fatal(err)
	}
	if l := listNamed(t, d.a.svc, d.alice, "Groceries"); !slices.Contains(emails(l.Members), d.bob.email) {
		t.Errorf("Bob was dropped for a peer that is down: %v", emails(l.Members))
	}
	if len(d.a.notices.sent) != 1 || !strings.Contains(d.a.notices.sent[0].body, "will be sent again") {
		t.Errorf("notices = %+v", d.a.notices.sent)
	}
}

func gListID(t *testing.T, n *node, listID int64) int64 {
	t.Helper()
	id, err := countRows(n, `SELECT "g_task_list_id" FROM "task_list" WHERE "id" = ?`, listID)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Categories and an assignee are the task's: they cross Domains with it,
// only a member can be assigned, and someone removed from the list is no
// longer shown as its assignee (RFC 16.3).
func TestCategoriesAndAssignee(t *testing.T) {
	d := newTwoDomains(t)
	ctx := context.Background()
	list, _ := d.shared(t, "Chores")

	vacuum, err := d.a.svc.CreateTask(ctx, d.alice.customerID, list.ListID, TaskInput{Title: ptr("Vacuum"),
		Categories: &[]string{"Red category", " home ", "", "HOME"},
		Assignee:   Opt[string]{Set: true, Value: ptr("Bob@B.test")}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(vacuum.Categories, []string{"Red category", "home"}) || vacuum.Assignee == nil ||
		*vacuum.Assignee != "bob@b.test" {
		t.Fatalf("Alice's task = %v, %v; want the categories trimmed and once, and Bob", vacuum.Categories, vacuum.Assignee)
	}
	e := d.a.take()
	if len(e.tasks) != 1 || !slices.Equal(e.tasks[0].Task.Categories, []string{"Red category", "home"}) ||
		e.tasks[0].Task.Assignee != "bob@b.test" {
		t.Fatalf("the task sent = %+v", e.tasks)
	}
	for _, out := range e.tasks {
		if err := d.b.deliverTask(out); err != nil {
			t.Fatal(err)
		}
	}
	got := taskTitled(tasksIn(t, d.b.svc, d.bob, "Chores"), "Vacuum")
	if got == nil || !slices.Equal(got.Categories, []string{"Red category", "home"}) || got.Assignee == nil ||
		*got.Assignee != "bob@b.test" {
		t.Fatalf("Bob's task = %+v", got)
	}

	// Bob changes them, and Alice sees his change.
	if _, err := d.b.svc.UpdateTask(ctx, d.bob.customerID, got.TaskID, TaskInput{Categories: &[]string{"Work"},
		Assignee: Opt[string]{Set: true, Value: ptr("alice@a.test")}}); err != nil {
		t.Fatal(err)
	}
	flush(t, d.nodes)
	got = taskTitled(tasksIn(t, d.a.svc, d.alice, "Chores"), "Vacuum")
	if !slices.Equal(got.Categories, []string{"Work"}) || got.Assignee == nil || *got.Assignee != "alice@a.test" {
		t.Fatalf("Alice's task after Bob's change = %v, %v", got.Categories, got.Assignee)
	}

	// Only a member is assigned.
	if _, err := d.a.svc.UpdateTask(ctx, d.alice.customerID, vacuum.TaskID,
		TaskInput{Assignee: Opt[string]{Set: true, Value: ptr("carol@b.test")}}); !errors.Is(err, ErrBadInput) {
		t.Errorf("assigning someone who is not a member = %v; want ErrBadInput", err)
	}
	if _, err := d.a.svc.UpdateTask(ctx, d.alice.customerID, vacuum.TaskID,
		TaskInput{Categories: &[]string{strings.Repeat("x", 256)}}); !errors.Is(err, ErrBadInput) {
		t.Errorf("a category of 256 bytes = %v; want ErrBadInput", err)
	}

	// Assigned to Bob, who is then removed: nobody.
	if _, err := d.a.svc.UpdateTask(ctx, d.alice.customerID, vacuum.TaskID,
		TaskInput{Assignee: Opt[string]{Set: true, Value: ptr(d.bob.email)}}); err != nil {
		t.Fatal(err)
	}
	flush(t, d.nodes)
	if _, err := d.a.svc.RemoveMember(ctx, d.alice.customerID, list.ListID, d.bob.email); err != nil {
		t.Fatal(err)
	}
	flush(t, d.nodes)
	got = taskTitled(tasksIn(t, d.a.svc, d.alice, "Chores"), "Vacuum")
	if got.Assignee != nil {
		t.Errorf("the assignee after Bob was removed = %v; want nobody", *got.Assignee)
	}

	// Assigned to Alice and moved to her own list: both are kept. Cleared
	// with null.
	if _, err := d.a.svc.UpdateTask(ctx, d.alice.customerID, vacuum.TaskID,
		TaskInput{Assignee: Opt[string]{Set: true, Value: ptr(d.alice.email)}}); err != nil {
		t.Fatal(err)
	}
	mine, _ := d.a.svc.CreateList(ctx, d.alice.customerID, d.alice.mailboxID, NewList{Name: "Mine"})
	moved, err := d.a.svc.UpdateTask(ctx, d.alice.customerID, vacuum.TaskID, TaskInput{ListID: mine.ListID})
	if err != nil || moved == nil || !slices.Equal(moved.Categories, []string{"Work"}) || moved.Assignee == nil {
		t.Fatalf("moved = %+v, %v; want its categories and Alice kept", moved, err)
	}
	cleared, err := d.a.svc.UpdateTask(ctx, d.alice.customerID, moved.TaskID,
		TaskInput{Assignee: Opt[string]{Set: true}, Categories: &[]string{}})
	if err != nil || cleared.Assignee != nil || len(cleared.Categories) != 0 {
		t.Errorf("cleared = %+v, %v", cleared, err)
	}
}
