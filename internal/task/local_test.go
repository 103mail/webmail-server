package task

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

var start = time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

// Lists on one Server without federation: the owner creates, renames and
// shares a list; a member sees it, keeps their own settings for it, cannot
// rename or share it, and leaves it; the owner deletes it for everyone.
func TestListsOnOneServer(t *testing.T) {
	now := start
	n := newNode(t, "", &now)
	ctx := context.Background()
	alice := newPerson(t, n.db, "alice@example.test", "Alice")
	bob := newPerson(t, n.db, "bob@example.test", "Bob")
	carol := newPerson(t, n.db, "carol@example.test", "Carol")

	if _, err := n.svc.CreateList(ctx, alice.customerID, alice.mailboxID, NewList{Name: " "}); !errors.Is(err, ErrBadInput) {
		t.Errorf("a list without a name: %v", err)
	}
	if l, err := n.svc.CreateList(ctx, alice.customerID, bob.mailboxID, NewList{Name: "x"}); err != nil || l != nil {
		t.Errorf("a list in someone else's mailbox = %+v, %v", l, err)
	}
	fedID := "018f4d2b-9f21-7890-abcd-ef01234567e1"
	groceries, err := n.svc.CreateList(ctx, alice.customerID, alice.mailboxID, NewList{Name: "Groceries", FederationID: strings.ToUpper(fedID)})
	if err != nil || groceries == nil {
		t.Fatalf("CreateList = %+v, %v", groceries, err)
	}
	if groceries.FederationID != fedID || !groceries.IsOwner || groceries.IsShared || groceries.OwnerEmail != alice.email ||
		groceries.Revision != 1 || groceries.Position != 1 || !slices.Equal(emails(groceries.Members), []string{alice.email}) ||
		groceries.Members[0].Name != "Alice" {
		t.Errorf("new list = %+v", groceries)
	}
	again, err := n.svc.CreateList(ctx, alice.customerID, alice.mailboxID, NewList{Name: "Groceries again", FederationID: fedID})
	if err != nil || again.ListID != groceries.ListID || again.Name != "Groceries" {
		t.Errorf("a repeated create = %+v, %v; want the list as it is", again, err)
	}
	if _, err := n.svc.CreateList(ctx, bob.customerID, bob.mailboxID, NewList{Name: "x", FederationID: fedID}); !errors.Is(err, ErrBadInput) {
		t.Errorf("someone else's federation id: %v", err)
	}
	if _, err := n.svc.CreateList(ctx, bob.customerID, bob.mailboxID, NewList{Name: "x", FederationID: "not-a-uuid"}); !errors.Is(err, ErrBadInput) {
		t.Errorf("a federation id that is not a UUID: %v", err)
	}

	// Sharing with someone with no account here is refused at once, and
	// the owner is told.
	added, list, err := n.svc.AddMember(ctx, alice.customerID, groceries.ListID, "nobody@example.test")
	if err != nil || added || list == nil || list.IsShared {
		t.Errorf("sharing with nobody = %v, %+v, %v", added, list, err)
	}
	if len(n.notices.sent) != 1 || n.notices.sent[0].subject != "Sharing failed: Groceries" ||
		!strings.Contains(n.notices.sent[0].body, "nobody@example.test") || n.notices.sent[0].recipient != alice.email {
		t.Errorf("notices = %+v", n.notices.sent)
	}
	if _, _, err := n.svc.AddMember(ctx, alice.customerID, groceries.ListID, "not an address"); !errors.Is(err, ErrBadInput) {
		t.Errorf("sharing with a non-address: %v", err)
	}
	added, list, err = n.svc.AddMember(ctx, alice.customerID, groceries.ListID, "Bob@Example.test")
	if err != nil || !added || !list.IsShared || list.Revision != 2 || !slices.Equal(emails(list.Members), []string{alice.email, bob.email}) {
		t.Fatalf("sharing with Bob = %v, %+v, %v", added, list, err)
	}
	bobs := listNamed(t, n.svc, bob, "Groceries")
	if bobs == nil || bobs.IsOwner || !bobs.IsShared || bobs.ListID == groceries.ListID || bobs.MailboxID != bob.mailboxID {
		t.Fatalf("Bob's copy = %+v", bobs)
	}

	// Only the owner renames and shares; everyone keeps their own settings.
	if _, err := n.svc.UpdateList(ctx, bob.customerID, bobs.ListID, ListChange{Name: ptr("Mine")}); !errors.Is(err, ErrNotOwner) {
		t.Errorf("Bob renaming: %v", err)
	}
	if _, _, err := n.svc.AddMember(ctx, bob.customerID, bobs.ListID, carol.email); !errors.Is(err, ErrNotOwner) {
		t.Errorf("Bob sharing: %v", err)
	}
	if _, err := n.svc.RemoveMember(ctx, bob.customerID, bobs.ListID, alice.email); !errors.Is(err, ErrNotOwner) {
		t.Errorf("Bob removing: %v", err)
	}
	group, err := n.svc.CreateGroup(ctx, bob.customerID, NewGroup{Name: "Home"})
	if err != nil || group.GroupID == 0 || group.Position != 1 {
		t.Fatalf("CreateGroup = %+v, %v", group, err)
	}
	changed, err := n.svc.UpdateList(ctx, bob.customerID, bobs.ListID, ListChange{GroupID: &group.GroupID, Theme: ptr(3),
		SortBy: ptr("due"), SortReverse: ptr(true), HideCompleted: ptr(true), Position: ptr(0.5), Name: ptr("Groceries")})
	if err != nil || changed.GroupID != group.GroupID || changed.Theme != 3 || changed.SortBy != "due" || !changed.SortReverse ||
		!changed.HideCompleted || changed.Position != 0.5 {
		t.Errorf("Bob's settings = %+v, %v", changed, err)
	}
	if _, err := n.svc.UpdateList(ctx, bob.customerID, bobs.ListID, ListChange{SortBy: ptr("colour")}); !errors.Is(err, ErrBadInput) {
		t.Errorf("an unknown order: %v", err)
	}
	if _, err := n.svc.UpdateList(ctx, bob.customerID, bobs.ListID, ListChange{GroupID: ptr(int64(999))}); !errors.Is(err, ErrBadInput) {
		t.Errorf("a group Bob does not have: %v", err)
	}
	if l := listNamed(t, n.svc, alice, "Groceries"); l.SortBy != "" || l.GroupID != 0 {
		t.Errorf("Bob's settings reached Alice: %+v", l)
	}
	renamed, err := n.svc.UpdateList(ctx, alice.customerID, groceries.ListID, ListChange{Name: ptr("Shopping")})
	if err != nil || renamed.Name != "Shopping" || renamed.Revision != 3 {
		t.Errorf("Alice renaming = %+v, %v", renamed, err)
	}
	if l := listNamed(t, n.svc, bob, "Shopping"); l == nil || l.GroupID != group.GroupID {
		t.Errorf("Bob after the rename = %+v", l)
	}

	// Ungrouping keeps the list.
	if ok, err := n.svc.DeleteGroup(ctx, bob.customerID, group.GroupID); err != nil || !ok {
		t.Fatalf("DeleteGroup = %v, %v", ok, err)
	}
	if l := listNamed(t, n.svc, bob, "Shopping"); l == nil || l.GroupID != 0 {
		t.Errorf("Bob's list after ungrouping = %+v", l)
	}
	if groups, _ := n.svc.ListGroups(ctx, bob.customerID); len(groups) != 0 {
		t.Errorf("groups after deleting = %+v", groups)
	}
	if g, err := n.svc.UpdateGroup(ctx, bob.customerID, group.GroupID, GroupChange{Name: ptr("x")}); err != nil || g != nil {
		t.Errorf("changing a deleted group = %+v, %v", g, err)
	}

	// Carol joins, Bob leaves, and Alice removes Carol.
	if added, _, err := n.svc.AddMember(ctx, alice.customerID, groceries.ListID, carol.email); err != nil || !added {
		t.Fatal(added, err)
	}
	if ok, err := n.svc.DeleteList(ctx, bob.customerID, bobs.ListID); err != nil || !ok {
		t.Fatalf("Bob leaving = %v, %v", ok, err)
	}
	if l := listNamed(t, n.svc, bob, "Shopping"); l != nil {
		t.Errorf("Bob still has the list after leaving: %+v", l)
	}
	if l := listNamed(t, n.svc, alice, "Shopping"); !slices.Equal(emails(l.Members), []string{alice.email, carol.email}) {
		t.Errorf("members after Bob left = %v", emails(l.Members))
	}
	if _, err := n.svc.RemoveMember(ctx, alice.customerID, groceries.ListID, alice.email); !errors.Is(err, ErrBadInput) {
		t.Errorf("the owner removing themselves: %v", err)
	}
	if _, err := n.svc.RemoveMember(ctx, alice.customerID, groceries.ListID, bob.email); !errors.Is(err, ErrBadInput) {
		t.Errorf("removing someone who is not a member: %v", err)
	}
	if ok, err := n.svc.RemoveMember(ctx, alice.customerID, groceries.ListID, carol.email); err != nil || !ok {
		t.Fatalf("RemoveMember = %v, %v", ok, err)
	}
	if l := listNamed(t, n.svc, carol, "Shopping"); l != nil {
		t.Errorf("Carol still has the list after being removed: %+v", l)
	}
	// Adding Bob again brings his copy back.
	if added, _, err := n.svc.AddMember(ctx, alice.customerID, groceries.ListID, bob.email); err != nil || !added {
		t.Fatal(added, err)
	}
	if l := listNamed(t, n.svc, bob, "Shopping"); l == nil || l.ListID != bobs.ListID {
		t.Errorf("Bob added again = %+v", l)
	}

	// The owner deletes it for everyone.
	if ok, err := n.svc.DeleteList(ctx, alice.customerID, groceries.ListID); err != nil || !ok {
		t.Fatalf("DeleteList = %v, %v", ok, err)
	}
	for _, p := range []person{alice, bob, carol} {
		if lists, _ := n.svc.ListLists(ctx, p.customerID); len(lists) != 0 {
			t.Errorf("%s still has %+v", p.email, lists)
		}
	}
	if ok, err := n.svc.DeleteList(ctx, alice.customerID, groceries.ListID); err != nil || ok {
		t.Errorf("deleting it again = %v, %v", ok, err)
	}
	if l, err := n.svc.UpdateList(ctx, alice.customerID, groceries.ListID, ListChange{Theme: ptr(1)}); err != nil || l != nil {
		t.Errorf("changing a deleted list = %+v, %v", l, err)
	}
}

// Tasks on one Server: what every member sees is the task's, My Day and the
// reminder are each person's own, an older change is stored and shown
// nowhere, a move is a delete and a create, and a deleted task stays deleted.
func TestTasksOnOneServer(t *testing.T) {
	now := start
	n := newNode(t, "", &now)
	ctx := context.Background()
	alice := newPerson(t, n.db, "alice@example.test", "Alice")
	bob := newPerson(t, n.db, "bob@example.test", "Bob")
	list, _ := n.svc.CreateList(ctx, alice.customerID, alice.mailboxID, NewList{Name: "Groceries"})
	if _, _, err := n.svc.AddMember(ctx, alice.customerID, list.ListID, bob.email); err != nil {
		t.Fatal(err)
	}
	bobList := listNamed(t, n.svc, bob, "Groceries")

	if _, err := n.svc.CreateTask(ctx, alice.customerID, list.ListID, TaskInput{}); !errors.Is(err, ErrBadInput) {
		t.Errorf("a task without a title: %v", err)
	}
	if tk, err := n.svc.CreateTask(ctx, alice.customerID, 999, title("x")); err != nil || tk != nil {
		t.Errorf("a task in a list Alice does not have = %+v, %v", tk, err)
	}
	fedID := "018f4d2b-9f21-7890-abcd-ef01234567f1"
	in := title("Milk")
	in.FederationID = fedID
	in.MyDay = Opt[string]{Set: true, Value: ptr("2026-12-17")}
	milk, err := n.svc.CreateTask(ctx, alice.customerID, list.ListID, in)
	if err != nil || milk == nil || milk.FederationID != fedID || milk.CreatedBy != alice.email || milk.Position != 0 ||
		milk.MyDay == nil || *milk.MyDay != "2026-12-17" || milk.ChangedAt != "2026-12-17T10:00:00+00:00" {
		t.Fatalf("CreateTask = %+v, %v", milk, err)
	}
	if again, err := n.svc.CreateTask(ctx, alice.customerID, list.ListID, in); err != nil || again.TaskID != milk.TaskID {
		t.Errorf("a repeated create = %+v, %v", again, err)
	}
	bread, _ := n.svc.CreateTask(ctx, bob.customerID, bobList.ListID, title("Bread"))
	if bread == nil || bread.Position != 1 || bread.CreatedBy != bob.email {
		t.Fatalf("Bob's task = %+v", bread)
	}
	got := tasksIn(t, n.svc, bob, "Groceries")
	if !slices.Equal(titles(got), []string{"Milk", "Bread"}) || got[0].MyDay != nil || got[0].TaskID != milk.TaskID {
		t.Errorf("Bob sees %+v: Milk, then Bread, and Alice's My Day is hers", got)
	}

	now = now.Add(time.Minute)
	due := "2026-12-18"
	change := TaskInput{IsDone: ptr(true), IsImportant: ptr(true), DueDate: Opt[string]{Set: true, Value: &due},
		Repeat: Opt[Repeat]{Set: true, Value: &Repeat{Every: 1, Unit: "week", Weekdays: []string{"fr"}}},
		Steps:  &[]Step{{ID: "018f4d2b-9f21-7890-abcd-ef01234567f3", Title: "Oat milk"}, {Title: "Soy milk", IsDone: true}},
		Note:   ptr("the big one"), RemindAt: Opt[time.Time]{Set: true, Value: ptr(start.Add(time.Hour))}}
	changed, err := n.svc.UpdateTask(ctx, bob.customerID, milk.TaskID, change)
	if err != nil || !changed.IsDone || changed.DoneAt == nil || *changed.DoneAt != "2026-12-17T10:01:00+00:00" ||
		changed.Repeat == nil || len(changed.Steps) != 2 || changed.Steps[1].ID == "" || !changed.Steps[1].IsDone ||
		changed.ChangedBy != bob.email || changed.RemindAt == nil || changed.ListID != bobList.ListID {
		t.Fatalf("Bob's change = %+v, %v", changed, err)
	}
	shown := start.Add(time.Hour)
	if tk, err := n.svc.UpdateTask(ctx, bob.customerID, milk.TaskID, TaskInput{RemindedAt: Opt[time.Time]{Set: true, Value: &shown}}); err != nil ||
		tk.RemindedAt == nil || *tk.RemindedAt != "2026-12-17T11:00:00+00:00" || tk.RemindAt == nil {
		t.Errorf("marking the reminder shown = %+v, %v", tk, err)
	}
	if tk, _ := n.svc.UpdateTask(ctx, bob.customerID, milk.TaskID, TaskInput{RemindAt: Opt[time.Time]{Set: true, Value: ptr(start.Add(2 * time.Hour))}}); tk.RemindedAt != nil {
		t.Errorf("a new reminder kept remindedAt: %+v", tk)
	}
	aliceMilk := taskTitled(tasksIn(t, n.svc, alice, "Groceries"), "Milk")
	if !aliceMilk.IsDone || aliceMilk.Note != "the big one" || aliceMilk.RemindAt != nil || aliceMilk.RemindedAt != nil || aliceMilk.MyDay == nil ||
		aliceMilk.DueDate == nil || *aliceMilk.DueDate != due {
		t.Errorf("Alice sees %+v: Bob's change, her own My Day, not his reminder", aliceMilk)
	}

	for name, bad := range map[string]TaskInput{
		"a repeat without a due date": {DueDate: Opt[string]{Set: true}, Repeat: Opt[Repeat]{Set: true, Value: &Repeat{Every: 1, Unit: "day"}}},
		"an unknown unit":             {Repeat: Opt[Repeat]{Set: true, Value: &Repeat{Every: 1, Unit: "hour"}}},
		"a date that is not one":      {DueDate: Opt[string]{Set: true, Value: ptr("18-12-2026")}},
		"an empty title":              {Title: ptr("")},
		"a step id that is no UUID":   {Steps: &[]Step{{ID: "1", Title: "x"}}},
		"a step twice":                {Steps: &[]Step{{ID: "018f4d2b-9f21-7890-abcd-ef01234567f3", Title: "x"}, {ID: "018f4d2b-9f21-7890-abcd-ef01234567f3", Title: "y"}}},
		"a My Day that is not a date": {MyDay: Opt[string]{Set: true, Value: ptr("today")}},
	} {
		if _, err := n.svc.UpdateTask(ctx, bob.customerID, milk.TaskID, bad); !errors.Is(err, ErrBadInput) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Clearing the due date clears the repeat with it.
	cleared, err := n.svc.UpdateTask(ctx, alice.customerID, milk.TaskID, TaskInput{DueDate: Opt[string]{Set: true}})
	if err != nil || cleared.DueDate != nil || cleared.Repeat != nil {
		t.Errorf("clearing the due date = %+v, %v", cleared, err)
	}

	// A change made earlier than the winning one, sent late by an offline
	// client, is stored and changes nothing shown (RFC 16.4).
	now = now.Add(time.Minute)
	older := title("Whole milk")
	older.ChangedAt = ptr(start.Add(30 * time.Second))
	late, err := n.svc.UpdateTask(ctx, alice.customerID, milk.TaskID, older)
	if err != nil || late.Title != "Milk" {
		t.Errorf("a late change = %+v, %v; want Milk still", late, err)
	}
	if n, _ := countRows(n, `SELECT COUNT(*) FROM "g_task_revision" WHERE "title" = 'Whole milk'`); n != 1 {
		t.Errorf("the late change is stored %d times, want once", n)
	}
	// A change from the future counts as made now.
	future := title("Skimmed milk")
	future.ChangedAt = ptr(now.Add(time.Hour))
	if tk, _ := n.svc.UpdateTask(ctx, alice.customerID, milk.TaskID, future); tk.Title != "Skimmed milk" || tk.ChangedAt != "2026-12-17T10:02:00+00:00" {
		t.Errorf("a change from the future = %+v", tk)
	}

	// A client whose clock runs an hour behind still changes the task: its
	// changedAt moves by how far its clock was off when it sent the change.
	now = now.Add(time.Minute)
	behind := title("Oat milk")
	behind.ChangedAt, behind.SentAt = ptr(now.Add(-time.Hour-10*time.Second)), ptr(now.Add(-time.Hour))
	if tk, _ := n.svc.UpdateTask(ctx, alice.customerID, milk.TaskID, behind); tk.Title != "Oat milk" || tk.ChangedAt != "2026-12-17T10:02:50+00:00" {
		t.Errorf("a change from a clock an hour behind = %+v", tk)
	}

	// Moving to another list is deleting here and creating there, with the
	// mover's own state carried along.
	errands, _ := n.svc.CreateList(ctx, alice.customerID, alice.mailboxID, NewList{Name: "Errands"})
	moved, err := n.svc.UpdateTask(ctx, alice.customerID, milk.TaskID, TaskInput{ListID: errands.ListID, IsImportant: ptr(false)})
	if err != nil || moved == nil || moved.TaskID == milk.TaskID || moved.ListID != errands.ListID || moved.FederationID == fedID ||
		moved.Title != "Oat milk" || moved.IsImportant || moved.MyDay == nil || len(moved.Steps) != 2 {
		t.Fatalf("moving = %+v, %v", moved, err)
	}
	if got := titles(tasksIn(t, n.svc, bob, "Groceries")); !slices.Equal(got, []string{"Bread"}) {
		t.Errorf("Bob sees %v after the move, want Bread only", got)
	}
	old, err := n.svc.taskChange(ctx, alice.customerID, milk.TaskID)
	if err != nil || len(old) != 1 || !old[0].Deleted || old[0].FederationID != fedID {
		t.Errorf("the moved task in the feed = %+v, %v; want it deleted", old, err)
	}
	if tk, err := n.svc.UpdateTask(ctx, bob.customerID, moved.TaskID, title("x")); err != nil || tk != nil {
		t.Errorf("Bob changing a task in a list he does not have = %+v, %v", tk, err)
	}

	// Deleted is final: a later change does not bring it back.
	if ok, err := n.svc.DeleteTask(ctx, bob.customerID, bread.TaskID); err != nil || !ok {
		t.Fatalf("DeleteTask = %v, %v", ok, err)
	}
	if ok, _ := n.svc.DeleteTask(ctx, bob.customerID, bread.TaskID); ok {
		t.Error("a task was deleted twice")
	}
	if tk, err := n.svc.UpdateTask(ctx, alice.customerID, bread.TaskID, title("Rye bread")); err != nil || tk != nil {
		t.Errorf("changing a deleted task = %+v, %v", tk, err)
	}
	if got := tasksIn(t, n.svc, alice, "Groceries"); len(got) != 0 {
		t.Errorf("Alice sees %v in Groceries, want nothing", titles(got))
	}
}

func countRows(n *node, query string, args ...any) (int64, error) {
	var c int64
	err := n.db.QueryRowContext(context.Background(), query, args...).Scan(&c)
	return c, err
}

// The change feed gives every change a customer should see, whoever made
// it, each entity once per answer, in pages, and with since 0 everything
// they have and nothing deleted.
func TestChangeFeed(t *testing.T) {
	now := start
	n := newNode(t, "", &now)
	ctx := context.Background()
	alice := newPerson(t, n.db, "alice@example.test", "Alice")
	bob := newPerson(t, n.db, "bob@example.test", "Bob")

	all, err := n.svc.Changes(ctx, bob.customerID, 0)
	if err != nil || all.Cursor != 0 || all.More || len(all.Lists)+len(all.Tasks)+len(all.Groups) != 0 {
		t.Fatalf("an empty feed = %+v, %v", all, err)
	}
	if _, err := n.svc.Changes(ctx, bob.customerID, -1); !errors.Is(err, ErrBadInput) {
		t.Errorf("a negative cursor: %v", err)
	}
	list, _ := n.svc.CreateList(ctx, alice.customerID, alice.mailboxID, NewList{Name: "Groceries"})
	milk, _ := n.svc.CreateTask(ctx, alice.customerID, list.ListID, title("Milk"))
	gone, _ := n.svc.CreateTask(ctx, alice.customerID, list.ListID, title("Gone"))
	n.svc.DeleteTask(ctx, alice.customerID, gone.TaskID)

	// Bob is given the list, and with it every task in his feed.
	n.svc.AddMember(ctx, alice.customerID, list.ListID, bob.email)
	group, _ := n.svc.CreateGroup(ctx, bob.customerID, NewGroup{Name: "Home"})
	all, err = n.svc.Changes(ctx, bob.customerID, 0)
	if err != nil || all.Cursor == 0 || len(all.Lists) != 1 || len(all.Groups) != 1 || !slices.Equal(titles(all.Tasks), []string{"Milk"}) {
		t.Fatalf("Bob's whole state = %+v, %v", all, err)
	}
	cursor := all.Cursor

	n.svc.UpdateTask(ctx, alice.customerID, milk.TaskID, title("Oat milk"))
	n.svc.UpdateTask(ctx, alice.customerID, milk.TaskID, TaskInput{IsDone: ptr(true)})
	n.svc.UpdateGroup(ctx, bob.customerID, group.GroupID, GroupChange{Collapsed: ptr(true)})
	n.svc.UpdateTask(ctx, alice.customerID, milk.TaskID, TaskInput{MyDay: Opt[string]{Set: true, Value: ptr("2026-12-17")}})
	got, err := n.svc.Changes(ctx, bob.customerID, cursor)
	if err != nil || got.More || got.Cursor <= cursor || len(got.Tasks) != 1 || got.Tasks[0].Title != "Oat milk" ||
		!got.Tasks[0].IsDone || len(got.Groups) != 1 || !got.Groups[0].Collapsed || len(got.Lists) != 0 {
		t.Fatalf("Bob's changes = %+v, %v; Alice's My Day is not one of them", got, err)
	}
	if again, _ := n.svc.Changes(ctx, bob.customerID, got.Cursor); len(again.Tasks)+len(again.Lists)+len(again.Groups) != 0 || again.Cursor != got.Cursor {
		t.Errorf("nothing new = %+v", again)
	}

	// Pages: one change at a time, until there is no more.
	n.svc.pageSize = 1
	n.svc.CreateTask(ctx, alice.customerID, list.ListID, title("Eggs"))
	n.svc.CreateTask(ctx, alice.customerID, list.ListID, title("Tea"))
	var seen []string
	page, at := &Changes{More: true}, got.Cursor
	for page.More {
		if page, err = n.svc.Changes(ctx, bob.customerID, at); err != nil {
			t.Fatal(err)
		}
		at = page.Cursor
		seen = append(seen, titles(page.Tasks)...)
	}
	if !slices.Equal(seen, []string{"Eggs", "Tea"}) {
		t.Errorf("paged = %v", seen)
	}

	// Leaving shows the list and its tasks as deleted, with nothing of what
	// happens to it later.
	n.svc.pageSize = defaultPageSize
	bobList := listNamed(t, n.svc, bob, "Groceries")
	n.svc.DeleteList(ctx, bob.customerID, bobList.ListID)
	n.svc.UpdateList(ctx, alice.customerID, list.ListID, ListChange{Name: ptr("Secret")})
	n.svc.CreateTask(ctx, alice.customerID, list.ListID, title("Later"))
	n.svc.DeleteGroup(ctx, bob.customerID, group.GroupID)
	got, _ = n.svc.Changes(ctx, bob.customerID, at)
	if len(got.Lists) != 1 || !got.Lists[0].Deleted || got.Lists[0].Name != "" || len(got.Groups) != 1 || !got.Groups[0].Deleted {
		t.Errorf("after leaving = %+v", got)
	}
	if len(got.Tasks) != 0 {
		t.Errorf("Bob was told of tasks after leaving: %+v", got.Tasks)
	}
	if all, _ := n.svc.Changes(ctx, bob.customerID, 0); len(all.Lists)+len(all.Tasks)+len(all.Groups) != 0 {
		t.Errorf("Bob's whole state after leaving = %+v", all)
	}
	// A task change for a customer who holds the list no more shows it
	// deleted.
	tasks, err := n.svc.taskChange(ctx, bob.customerID, milk.TaskID)
	if err != nil || len(tasks) != 1 || !tasks[0].Deleted || tasks[0].Title != "" {
		t.Errorf("a task of a list left = %+v, %v", tasks, err)
	}
}

// Every customer gets one default list, Tasks, the first time a client asks,
// however many ask at once; it is not deleted, and for whoever it is shared
// with it is a list like any other.
func TestDefaultList(t *testing.T) {
	now := start
	n := newNode(t, "", &now)
	ctx := context.Background()
	alice := newPerson(t, n.db, "alice@example.test", "Alice")
	bob := newPerson(t, n.db, "bob@example.test", "Bob")
	for _, p := range []person{alice, bob} {
		if _, err := n.db.ExecContext(ctx, `UPDATE "customer" SET "default_mailbox_id" = ? WHERE "id" = ?`, p.mailboxID, p.customerID); err != nil {
			t.Fatal(err)
		}
	}

	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() {
			if i%2 == 0 {
				_, err := n.svc.ListLists(ctx, alice.customerID)
				errs <- err
			} else {
				_, err := n.svc.Changes(ctx, alice.customerID, 0)
				errs <- err
			}
		}()
	}
	for i := 0; i < 8; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	lists, err := n.svc.ListLists(ctx, alice.customerID)
	if err != nil || len(lists) != 1 || lists[0].Name != "Tasks" || !lists[0].IsDefault || !lists[0].IsOwner ||
		lists[0].MailboxID != alice.mailboxID {
		t.Fatalf("Alice's lists = %+v, %v; want one default Tasks list", lists, err)
	}
	if c, _ := countRows(n, `SELECT COUNT(*) FROM "g_task_list"`); c != 1 {
		t.Errorf("%d lists were made, want 1", c)
	}
	def := lists[0]
	if _, err := n.svc.DeleteList(ctx, alice.customerID, def.ListID); !errors.Is(err, ErrBadInput) {
		t.Errorf("deleting the default list: %v", err)
	}
	other, _ := n.svc.CreateList(ctx, alice.customerID, alice.mailboxID, NewList{Name: "Other"})
	if other.IsDefault {
		t.Errorf("a second list is default: %+v", other)
	}

	// Shared with Bob, it is not Bob's default; his own is.
	if _, _, err := n.svc.AddMember(ctx, alice.customerID, def.ListID, bob.email); err != nil {
		t.Fatal(err)
	}
	bobs, _ := n.svc.ListLists(ctx, bob.customerID)
	defaults := 0
	for _, l := range bobs {
		if l.IsDefault {
			defaults++
			if l.OwnerEmail != bob.email {
				t.Errorf("Bob's default is %+v", l)
			}
		}
	}
	if len(bobs) != 2 || defaults != 1 {
		t.Errorf("Bob's lists = %+v; want Alice's Tasks and his own default", bobs)
	}
	if ok, err := n.svc.DeleteList(ctx, bob.customerID, listNamed(t, n.svc, bob, "Tasks").ListID); err != nil || !ok {
		// Two lists are called Tasks for Bob; listNamed finds the first,
		// by position, which is Alice's: he leaves it.
		t.Errorf("Bob leaving Alice's Tasks = %v, %v", ok, err)
	}
}

// The API's arrays are arrays, never null.
func TestArraysAreNeverNull(t *testing.T) {
	now := start
	n := newNode(t, "", &now)
	ctx := context.Background()
	alice := newPerson(t, n.db, "alice@example.test", "Alice")
	list, _ := n.svc.CreateList(ctx, alice.customerID, alice.mailboxID, NewList{Name: "Groceries"})
	n.svc.CreateTask(ctx, alice.customerID, list.ListID, title("Milk"))
	for name, v := range map[string]func() (any, error){
		"lists":  func() (any, error) { return n.svc.ListLists(ctx, alice.customerID) },
		"groups": func() (any, error) { return n.svc.ListGroups(ctx, alice.customerID) },
		"tasks":  func() (any, error) { return n.svc.ListTasks(ctx, alice.customerID, []int64{list.ListID}) },
		"feed":   func() (any, error) { return n.svc.Changes(ctx, alice.customerID, 0) },
		"empty":  func() (any, error) { return n.svc.ListTasks(ctx, alice.customerID, nil) },
		"nobody": func() (any, error) { return n.svc.Changes(ctx, 999, 0) },
	} {
		got, err := v()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(got)
		if strings.Contains(string(raw), "null") && !onlyNullableNulls(string(raw)) {
			t.Errorf("%s: %s", name, raw)
		}
	}
}

// onlyNullableNulls reports whether every null in a JSON text is a field
// the API documents as nullable.
func onlyNullableNulls(raw string) bool {
	for _, field := range []string{"doneAt", "dueDate", "repeat", "myDay", "myDayAt", "remindAt", "remindedAt", "assignee"} {
		raw = strings.ReplaceAll(raw, `"`+field+`":null`, "")
	}
	return !strings.Contains(raw, "null")
}
