package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/103mail/webmail-server/internal/task"
)

// taskCall makes a request to the task group as the account whose token is
// as, and decodes the answer into out.
func (a *apiStack) taskCall(as, method, path, body string, out any) int {
	a.t.Helper()
	req := httptest.NewRequest(method, "/api/v1/task/"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+as)
	rec := httptest.NewRecorder()
	a.server.Handler().ServeHTTP(rec, req)
	if out != nil && rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			a.t.Fatalf("%s %s answered %s: %v", method, path, rec.Body.String(), err)
		}
	}
	return rec.Code
}

// The task group as task.yaml has it: the default list, sharing, tasks with
// their own fields and the members' ones, the change feed, and the
// statuses that say why a request is refused.
func TestTasksThroughTheAPI(t *testing.T) {
	a := newAPIStack(t)
	aliceID, _ := a.account("alice@example.test", "Alice")
	bobID, _ := a.account("bob@example.test", "Bob")
	alice, bob := "alice@example.test", "bob@example.test"
	id := func(n int64) string { return strconv.FormatInt(n, 10) }

	if status := a.taskCall("", http.MethodGet, "list/"+id(aliceID), "", nil); status != http.StatusUnauthorized {
		t.Errorf("without a token: %d", status)
	}
	if status := a.taskCall(alice, http.MethodGet, "list/"+id(bobID), "", nil); status != http.StatusNotFound {
		t.Errorf("someone else's lists: %d", status)
	}
	var lists []task.TaskList
	if status := a.taskCall(alice, http.MethodGet, "list/"+id(aliceID), "", &lists); status != 200 || len(lists) != 1 ||
		!lists[0].IsDefault || lists[0].Name != "Tasks" {
		t.Fatalf("Alice's lists = %d %+v; want her default Tasks list", status, lists)
	}
	mailboxID := lists[0].MailboxID

	var list task.TaskList
	if status := a.taskCall(alice, http.MethodPost, "list/"+id(mailboxID),
		`{"name":"Groceries","federationId":"018f4d2b-9f21-7890-abcd-ef01234567a1","theme":2}`, &list); status != 200 ||
		list.Name != "Groceries" || list.Theme != 2 || list.FederationID != "018f4d2b-9f21-7890-abcd-ef01234567a1" {
		t.Fatalf("POST list = %d %+v", status, list)
	}
	listID := id(list.ListID)
	if status := a.taskCall(alice, http.MethodPost, "list/"+id(mailboxID), `{"name":""}`, nil); status != 400 {
		t.Errorf("a list without a name: %d", status)
	}
	if status := a.taskCall(alice, http.MethodDelete, "list/"+id(lists[0].ListID), "", nil); status != 400 {
		t.Errorf("deleting the default list: %d", status)
	}

	var shared struct {
		Added bool          `json:"added"`
		List  task.TaskList `json:"list"`
	}
	if status := a.taskCall(alice, http.MethodPost, "member/"+listID, `{"email":"bob@example.test"}`, &shared); status != 200 ||
		!shared.Added || len(shared.List.Members) != 2 || shared.List.Members[0].Email != alice {
		t.Fatalf("POST member = %d %+v", status, shared)
	}
	var bobLists []task.TaskList
	a.taskCall(bob, http.MethodGet, "list/"+id(bobID), "", &bobLists)
	var bobList task.TaskList
	for _, l := range bobLists {
		if l.Name == "Groceries" {
			bobList = l
		}
	}
	if bobList.ListID == 0 || bobList.IsOwner || bobList.IsDefault {
		t.Fatalf("Bob's lists = %+v", bobLists)
	}
	if status := a.taskCall(bob, http.MethodPut, "list/"+id(bobList.ListID), `{"name":"Mine"}`, nil); status != 403 {
		t.Errorf("Bob renaming: %d", status)
	}
	if status := a.taskCall(bob, http.MethodPut, "list/"+id(bobList.ListID), `{"hideCompleted":true,"sortBy":"due"}`, &bobList); status != 200 ||
		!bobList.HideCompleted || bobList.SortBy != "due" {
		t.Errorf("Bob's own settings = %d %+v", status, bobList)
	}

	var milk task.Task
	if status := a.taskCall(alice, http.MethodPost, "task/"+listID,
		`{"title":"Milk","federationId":"018f4d2b-9f21-7890-abcd-ef01234567b1","dueDate":"2026-12-18",`+
			`"repeat":{"every":1,"unit":"week","weekdays":["fr"]},"myDay":"2026-12-17",`+
			`"steps":[{"id":"018f4d2b-9f21-7890-abcd-ef01234567b3","title":"Oat milk"}],"changedAt":"2026-01-01T10:00:00Z"}`,
		&milk); status != 200 || milk.Title != "Milk" || milk.Repeat == nil || milk.MyDay == nil || len(milk.Steps) != 1 ||
		milk.ChangedAt != "2026-01-01T10:00:00+00:00" {
		t.Fatalf("POST task = %d %+v", status, milk)
	}
	var labelled task.Task
	if status := a.taskCall(bob, http.MethodPut, "task/"+id(milk.TaskID),
		`{"categories":["Red category"," Errands ","errands"],"assignee":"Alice@Example.test"}`, &labelled); status != 200 ||
		len(labelled.Categories) != 2 || labelled.Categories[1] != "Errands" || labelled.Assignee == nil ||
		*labelled.Assignee != alice {
		t.Fatalf("Bob's categories and assignee = %d %+v", status, labelled)
	}
	if status := a.taskCall(bob, http.MethodPut, "task/"+id(milk.TaskID), `{"assignee":"carol@example.test"}`, nil); status != 400 {
		t.Errorf("assigning someone who is not a member: %d", status)
	}
	if status := a.taskCall(bob, http.MethodPut, "task/"+id(milk.TaskID), `{"categories":null,"assignee":null}`, &labelled); status != 200 ||
		len(labelled.Categories) != 0 || labelled.Assignee != nil {
		t.Errorf("clearing categories and assignee = %d %+v", status, labelled)
	}
	if status := a.taskCall(alice, http.MethodPost, "task/"+listID, `{"note":"no title"}`, nil); status != 400 {
		t.Errorf("a task without a title: %d", status)
	}
	if status := a.taskCall(alice, http.MethodPost, "task/"+listID, `{"title":"x","dueDate":"tomorrow"}`, nil); status != 400 {
		t.Errorf("a due date that is not a date: %d", status)
	}

	var changed task.Task
	if status := a.taskCall(bob, http.MethodPut, "task/"+id(milk.TaskID),
		`{"isDone":true,"dueDate":null,"remindAt":"2026-12-18T08:00:00Z","remindedAt":"2026-12-18T08:00:05Z"}`, &changed); status != 200 ||
		!changed.IsDone || changed.DueDate != nil || changed.Repeat != nil || changed.MyDay != nil ||
		changed.RemindAt == nil || changed.RemindedAt == nil || changed.ListID != bobList.ListID {
		t.Fatalf("Bob's change = %d %+v", status, changed)
	}
	var tasks []task.Task
	if status := a.taskCall(alice, http.MethodGet, "task/"+listID, "", &tasks); status != 200 || len(tasks) != 1 ||
		!tasks[0].IsDone || tasks[0].RemindAt != nil || tasks[0].MyDay == nil {
		t.Errorf("Alice's tasks = %d %+v", status, tasks)
	}

	var feed task.Changes
	if status := a.taskCall(bob, http.MethodGet, "change/"+id(bobID)+"?since=0", "", &feed); status != 200 ||
		feed.Cursor == 0 || len(feed.Tasks) != 1 || len(feed.Lists) != 2 || feed.Groups == nil {
		t.Fatalf("Bob's feed = %d %+v", status, feed)
	}
	if status := a.taskCall(bob, http.MethodGet, "change/"+id(bobID)+"?since=-1", "", nil); status != 400 {
		t.Errorf("a negative cursor: %d", status)
	}
	if status := a.taskCall(bob, http.MethodGet, "change/"+id(aliceID), "", nil); status != 404 {
		t.Errorf("someone else's feed: %d", status)
	}

	// Moving gives a new task; the old one shows deleted in the feed.
	var errands task.TaskList
	a.taskCall(alice, http.MethodPost, "list/"+id(mailboxID), `{"name":"Errands"}`, &errands)
	cursor := feed.Cursor
	a.taskCall(alice, http.MethodGet, "change/"+id(aliceID), "", &feed)
	var moved task.Task
	if status := a.taskCall(alice, http.MethodPut, "task/"+id(milk.TaskID), `{"listId":`+id(errands.ListID)+`}`, &moved); status != 200 ||
		moved.TaskID == milk.TaskID || moved.FederationID == milk.FederationID || moved.ListID != errands.ListID {
		t.Fatalf("moving = %d %+v", status, moved)
	}
	var after task.Changes
	a.taskCall(bob, http.MethodGet, "change/"+id(bobID)+"?since="+id(cursor), "", &after)
	if len(after.Tasks) != 1 || !after.Tasks[0].Deleted || after.Tasks[0].TaskID != milk.TaskID {
		t.Errorf("Bob's feed after the move = %+v", after)
	}

	// Removing a member answers the list; the address may come in a body.
	var left task.TaskList
	if status := a.taskCall(alice, http.MethodDelete, "member/"+listID, `{"email":"bob@example.test"}`, &left); status != 200 ||
		len(left.Members) != 1 || left.ListID != list.ListID {
		t.Errorf("DELETE member with a body = %d %+v", status, left)
	}
	a.taskCall(alice, http.MethodPost, "member/"+listID, `{"email":"bob@example.test"}`, nil)
	if status := a.taskCall(alice, http.MethodDelete, "member/"+listID+"?email=bob@example.test", "", &left); status != 200 ||
		len(left.Members) != 1 {
		t.Errorf("DELETE member with a query = %d %+v", status, left)
	}
	if status := a.taskCall(alice, http.MethodDelete, "member/"+listID+"?email=bob@example.test", "", nil); status != 400 {
		t.Errorf("removing someone who is not a member: %d", status)
	}

	var group task.Group
	if status := a.taskCall(alice, http.MethodPost, "group/"+id(aliceID), `{"name":"Home"}`, &group); status != 200 || group.GroupID == 0 {
		t.Fatalf("POST group = %d %+v", status, group)
	}
	if status := a.taskCall(alice, http.MethodPut, "group/"+id(group.GroupID), `{"collapsed":true}`, &group); status != 200 || !group.Collapsed {
		t.Errorf("PUT group = %d %+v", status, group)
	}
	if status := a.taskCall(alice, http.MethodDelete, "group/"+id(group.GroupID), "", nil); status != 200 {
		t.Errorf("DELETE group = %d", status)
	}
	if status := a.taskCall(alice, http.MethodDelete, "group/"+id(group.GroupID), "", nil); status != 404 {
		t.Errorf("DELETE group again = %d", status)
	}
	if status := a.taskCall(alice, http.MethodDelete, "task/"+id(moved.TaskID), "", nil); status != 200 {
		t.Errorf("DELETE task = %d", status)
	}
	if status := a.taskCall(alice, http.MethodPut, "task/"+id(moved.TaskID), `{"title":"x"}`, nil); status != 404 {
		t.Errorf("changing a deleted task = %d", status)
	}
	if status := a.taskCall(alice, http.MethodDelete, "list/"+listID, "", nil); status != 200 {
		t.Errorf("DELETE list = %d", status)
	}
}
