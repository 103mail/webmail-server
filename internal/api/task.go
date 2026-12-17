package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/103mail/webmail-server/internal/task"
)

// handleTask implements /api/v1/task/{entity}/{id} (ADR 25).
func (s *Server) handleTask(w http.ResponseWriter, r *http.Request, req *request) (any, int) {
	if !req.Identity.Authenticated() {
		return nil, http.StatusUnauthorized
	}
	if s.tasks == nil {
		return nil, http.StatusNotFound
	}
	customerID := req.Identity.CustomerID
	ctx := r.Context()

	switch req.Entity {
	case "list":
		id := parseID(req.ID)
		if id == 0 {
			return nil, http.StatusBadRequest
		}
		switch req.Method {
		case http.MethodGet:
			if id != customerID {
				return nil, http.StatusNotFound
			}
			out, err := s.tasks.ListLists(ctx, customerID)
			return s.taskResult(w, r, out, err)
		case http.MethodPost:
			in := task.NewList{Name: req.str("name"), FederationID: req.str("federationId"),
				GroupID: req.int64("groupId"), Position: req.floatPtr("position"), Theme: int(req.int64("theme"))}
			out, err := s.tasks.CreateList(ctx, customerID, id, in)
			return s.taskFound(w, r, out, out == nil, err)
		case http.MethodPut:
			ch := task.ListChange{Name: req.strPtr("name"), GroupID: req.int64Ptr("groupId"),
				Position: req.floatPtr("position"), SortBy: req.strPtr("sortBy"),
				SortReverse: req.boolPtr("sortReverse"), HideCompleted: req.boolPtr("hideCompleted")}
			if theme := req.int64Ptr("theme"); theme != nil {
				v := int(*theme)
				ch.Theme = &v
			}
			out, err := s.tasks.UpdateList(ctx, customerID, id, ch)
			return s.taskFound(w, r, out, out == nil, err)
		case http.MethodDelete:
			ok, err := s.tasks.DeleteList(ctx, customerID, id)
			return s.taskFound(w, r, true, !ok, err)
		}
		return nil, http.StatusMethodNotAllowed

	case "member":
		id := parseID(req.ID)
		email := req.str("email")
		if email == "" && req.Method == http.MethodDelete {
			// A DELETE carries its fields in the query; some clients send
			// the address as a JSON body as well, or only there.
			email = deleteBodyEmail(r, s.cfg.MaxBodyBytes)
		}
		if id == 0 || email == "" {
			return nil, http.StatusBadRequest
		}
		switch req.Method {
		case http.MethodPost:
			added, list, err := s.tasks.AddMember(ctx, customerID, id, email)
			return s.taskFound(w, r, map[string]any{"added": added, "list": list}, list == nil, err)
		case http.MethodDelete:
			ok, err := s.tasks.RemoveMember(ctx, customerID, id, email)
			if err != nil || !ok {
				return s.taskFound(w, r, nil, !ok, err)
			}
			list, err := s.tasks.GetList(ctx, customerID, id)
			return s.taskFound(w, r, list, list == nil, err)
		}
		return nil, http.StatusMethodNotAllowed

	case "group":
		id := parseID(req.ID)
		if id == 0 {
			return nil, http.StatusBadRequest
		}
		switch req.Method {
		case http.MethodGet:
			if id != customerID {
				return nil, http.StatusNotFound
			}
			out, err := s.tasks.ListGroups(ctx, customerID)
			return s.taskResult(w, r, out, err)
		case http.MethodPost:
			if id != customerID {
				return nil, http.StatusNotFound
			}
			out, err := s.tasks.CreateGroup(ctx, customerID, task.NewGroup{Name: req.str("name"),
				Position: req.floatPtr("position")})
			return s.taskFound(w, r, out, out == nil, err)
		case http.MethodPut:
			out, err := s.tasks.UpdateGroup(ctx, customerID, id, task.GroupChange{Name: req.strPtr("name"),
				Position: req.floatPtr("position"), Collapsed: req.boolPtr("collapsed")})
			return s.taskFound(w, r, out, out == nil, err)
		case http.MethodDelete:
			ok, err := s.tasks.DeleteGroup(ctx, customerID, id)
			return s.taskFound(w, r, true, !ok, err)
		}
		return nil, http.StatusMethodNotAllowed

	case "task":
		switch req.Method {
		case http.MethodGet:
			listIDs, ok := parseIDs(req.ID)
			if !ok {
				return nil, http.StatusBadRequest
			}
			out, err := s.tasks.ListTasks(ctx, customerID, listIDs)
			return s.taskResult(w, r, out, err)
		case http.MethodPost:
			listID := parseID(req.ID)
			if listID == 0 {
				return nil, http.StatusBadRequest
			}
			in, ok := taskInput(req)
			if !ok || in.Title == nil {
				return nil, http.StatusBadRequest
			}
			in.FederationID = req.str("federationId")
			out, err := s.tasks.CreateTask(ctx, customerID, listID, in)
			return s.taskFound(w, r, out, out == nil, err)
		case http.MethodPut:
			taskID := parseID(req.ID)
			if taskID == 0 {
				return nil, http.StatusBadRequest
			}
			in, ok := taskInput(req)
			if !ok {
				return nil, http.StatusBadRequest
			}
			in.ListID = req.int64("listId")
			out, err := s.tasks.UpdateTask(ctx, customerID, taskID, in)
			return s.taskFound(w, r, out, out == nil, err)
		case http.MethodDelete:
			taskID := parseID(req.ID)
			if taskID == 0 {
				return nil, http.StatusBadRequest
			}
			ok, err := s.tasks.DeleteTask(ctx, customerID, taskID)
			return s.taskFound(w, r, true, !ok, err)
		}
		return nil, http.StatusMethodNotAllowed

	case "change":
		if req.Method != http.MethodGet {
			return nil, http.StatusMethodNotAllowed
		}
		id := parseID(req.ID)
		if id == 0 {
			return nil, http.StatusBadRequest
		}
		if id != customerID {
			return nil, http.StatusNotFound
		}
		var since int64
		if v := req.str("since"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				return nil, http.StatusBadRequest
			}
			since = n
		}
		out, err := s.tasks.Changes(ctx, customerID, since)
		return s.taskResult(w, r, out, err)
	}
	return nil, http.StatusNotFound
}

// taskResult answers the tasks domain's refusals with the status that says
// why: 403 for what only the owner can do, 400 for data it cannot take.
func (s *Server) taskResult(w http.ResponseWriter, r *http.Request, value any, err error) (any, int) {
	switch {
	case errors.Is(err, task.ErrNotOwner):
		return map[string]any{"error": "not_owner", "detail": err.Error()}, http.StatusForbidden
	case errors.Is(err, task.ErrBadInput):
		return map[string]any{"error": "invalid", "detail": err.Error()}, http.StatusBadRequest
	case err != nil:
		s.fail(w, r, err)
		return nil, 0
	}
	return value, http.StatusOK
}

// taskFound is taskResult for a call that may find nothing, which is 404.
func (s *Server) taskFound(w http.ResponseWriter, r *http.Request, value any, missing bool, err error) (any, int) {
	if err == nil && missing {
		return nil, http.StatusNotFound
	}
	return s.taskResult(w, r, value, err)
}

// taskInput reads the fields of a task a POST or PUT carries. It reports
// false when one cannot be read.
func taskInput(req *request) (task.TaskInput, bool) {
	in := task.TaskInput{
		Title:       req.strPtr("title"),
		Note:        req.strPtr("note"),
		IsImportant: req.boolPtr("isImportant"),
		IsDone:      req.boolPtr("isDone"),
		Position:    req.floatPtr("position"),
	}
	var ok bool
	if in.DueDate, ok = req.nullableStr("dueDate"); !ok {
		return in, false
	}
	if in.MyDay, ok = req.nullableStr("myDay"); !ok {
		return in, false
	}
	if in.RemindAt, ok = req.nullableTime("remindAt"); !ok {
		return in, false
	}
	if in.RemindedAt, ok = req.nullableTime("remindedAt"); !ok {
		return in, false
	}
	if v := req.str("changedAt"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return in, false
		}
		t = t.UTC()
		in.ChangedAt = &t
	}
	if v := req.str("sentAt"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return in, false
		}
		t = t.UTC()
		in.SentAt = &t
	}
	if raw, present := req.Data["repeat"]; present {
		in.Repeat.Set = true
		if raw != nil {
			var rep task.Repeat
			if !remarshal(raw, &rep) {
				return in, false
			}
			in.Repeat.Value = &rep
		}
	}
	if in.Assignee, ok = req.nullableStr("assignee"); !ok {
		return in, false
	}
	if raw, present := req.Data["categories"]; present {
		categories := []string{}
		if raw != nil && !remarshal(raw, &categories) {
			return in, false
		}
		if categories == nil {
			categories = []string{}
		}
		in.Categories = &categories
	}
	if raw, present := req.Data["steps"]; present && raw != nil {
		var steps []task.Step
		if !remarshal(raw, &steps) {
			return in, false
		}
		if steps == nil {
			steps = []task.Step{}
		}
		in.Steps = &steps
	}
	return in, true
}

// remarshal reads a nested JSON value of the body into a Go value.
func remarshal(raw any, into any) bool {
	buf, err := json.Marshal(raw)
	if err != nil {
		return false
	}
	return json.Unmarshal(buf, into) == nil
}

// nullableTime reads a date-time field that null clears. It reports false
// when the value is neither.
func (r *request) nullableTime(key string) (task.Opt[time.Time], bool) {
	v, ok := r.nullableStr(key)
	if !ok || v.Value == nil {
		return task.Opt[time.Time]{Set: v.Set}, ok
	}
	t, err := time.Parse(time.RFC3339Nano, *v.Value)
	if err != nil {
		return task.Opt[time.Time]{}, false
	}
	t = t.UTC()
	return task.Opt[time.Time]{Set: true, Value: &t}, true
}

// deleteBodyEmail reads the email field of a JSON body a DELETE carries,
// empty when it has none.
func deleteBodyEmail(r *http.Request, limit int64) string {
	var body struct {
		Email string `json:"email"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, limit))
	if err != nil || len(raw) == 0 || json.Unmarshal(raw, &body) != nil {
		return ""
	}
	return body.Email
}

// nullableStr reads a string field that null clears. It reports false when
// the value is neither.
func (r *request) nullableStr(key string) (task.Opt[string], bool) {
	raw, present := r.Data[key]
	if !present {
		return task.Opt[string]{}, true
	}
	if raw == nil {
		return task.Opt[string]{Set: true}, true
	}
	v, ok := raw.(string)
	if !ok {
		return task.Opt[string]{}, false
	}
	if v == "" {
		return task.Opt[string]{Set: true}, true
	}
	return task.Opt[string]{Set: true, Value: &v}, true
}

func (r *request) floatPtr(key string) *float64 {
	switch v := r.Data[key].(type) {
	case float64:
		return &v
	case string:
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return &n
		}
	}
	return nil
}

func (r *request) int64Ptr(key string) *int64 {
	if _, ok := r.Data[key]; !ok {
		return nil
	}
	v := r.int64(key)
	return &v
}
