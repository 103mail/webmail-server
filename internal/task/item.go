package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/103mail/webmail-server/internal/federation"
	"github.com/103mail/webmail-server/internal/store"
)

// Opt is a field a change may set, clear with null, or leave alone.
type Opt[T any] struct {
	Set   bool
	Value *T
}

// TaskInput is what a client creates a task with, or changes in one. A nil
// field, or an Opt that is not Set, stays as it is.
type TaskInput struct {
	// FederationID is the UUID a client chose for a new task.
	FederationID string
	// ListID, on a change, moves the task to another list of the customer.
	ListID      int64
	Title       *string
	Note        *string
	IsImportant *bool
	IsDone      *bool
	DueDate     Opt[string]
	Repeat      Opt[Repeat]
	Steps       *[]Step
	// Categories replaces the task's categories; empty names and later
	// duplicates are dropped.
	Categories *[]string
	// Assignee assigns the task to a member of its list; null or "" is
	// nobody.
	Assignee Opt[string]
	Position *float64
	// MyDay and RemindAt are the customer's own (RFC 16.7).
	MyDay    Opt[string]
	RemindAt Opt[time.Time]
	// RemindedAt is when a device showed the reminder, so that the others
	// do not show it again.
	RemindedAt Opt[time.Time]
	// ChangedAt is when the user made the change, which an offline client
	// sends later. It is capped at the Server's clock.
	ChangedAt *time.Time
	// SentAt is the client's clock when it sent the change. With it,
	// ChangedAt moves onto the Server's clock, so that a client whose clock
	// runs behind does not lose its changes to older ones.
	SentAt *time.Time
}

// shared reports whether the input changes anything every member sees.
func (in *TaskInput) shared() bool {
	return in.Title != nil || in.Note != nil || in.IsImportant != nil || in.IsDone != nil || in.DueDate.Set ||
		in.Repeat.Set || in.Steps != nil || in.Categories != nil || in.Assignee.Set || in.Position != nil
}

// own reports whether the input changes anything that is the customer's own.
func (in *TaskInput) own() bool { return in.MyDay.Set || in.RemindAt.Set || in.RemindedAt.Set }

// changedAt is when a change counts as made: the client's time, moved by
// how far the client's clock is off when it sent it and capped at the
// Server's clock, or the Server's clock (ADR 25).
func (s *Service) changedAt(in *TaskInput) string {
	now := s.db.Clock().UTC().Truncate(time.Millisecond)
	if in.ChangedAt == nil {
		return federation.FormatTimestamp(now)
	}
	at := *in.ChangedAt
	if in.SentAt != nil {
		at = at.Add(now.Sub(*in.SentAt))
	}
	if at.After(now) {
		return federation.FormatTimestamp(now)
	}
	return federation.FormatTimestamp(at.UTC().Truncate(time.Millisecond))
}

// apply writes the shared fields of an input onto a revision, checking them
// as RFC 16.3 does. members are the members of the task's list, whom alone
// a task can be assigned to.
func apply(r *revision, in *TaskInput, at string, members []string) error {
	if in.Title != nil {
		r.title = *in.Title
	}
	if strings.TrimSpace(r.title) == "" || len(r.title) > 255 {
		return badInput("a title is 1 to 255 bytes")
	}
	if in.Note != nil {
		r.note = *in.Note
	}
	if len(r.note) > 65536 {
		return badInput("a note is at most 65536 bytes")
	}
	if in.IsImportant != nil {
		r.important = *in.IsImportant
	}
	if in.IsDone != nil && *in.IsDone != r.done {
		r.done = *in.IsDone
		r.doneAt = sql.NullTime{}
		if r.done {
			if t, err := federation.ParseTimestamp(at); err == nil {
				r.doneAt = sql.NullTime{Time: t, Valid: true}
			}
		}
	}
	if in.DueDate.Set {
		r.due = nil
		if in.DueDate.Value != nil && *in.DueDate.Value != "" {
			if !federation.IsDate(*in.DueDate.Value) {
				return badInput("dueDate is a date YYYY-MM-DD")
			}
			d := *in.DueDate.Value
			r.due = &d
		} else if !in.Repeat.Set {
			// A task without a due date does not repeat (RFC 16.3).
			r.repeat = nil
		}
	}
	if in.Repeat.Set {
		r.repeat = nil
		if in.Repeat.Value != nil {
			rep := *in.Repeat.Value
			if rep.Unit != "week" && len(rep.Weekdays) == 0 {
				rep.Weekdays = nil
			}
			if err := rep.Validate(); err != nil {
				return badInput("%v", err)
			}
			r.repeat = &rep
		}
	}
	if r.repeat != nil && r.due == nil {
		return badInput("only a task with a due date repeats")
	}
	if in.Steps != nil {
		if len(*in.Steps) > 100 {
			return badInput("a task has at most 100 steps")
		}
		steps := make([]federation.TaskStep, 0, len(*in.Steps))
		var ids []string
		for _, st := range *in.Steps {
			id := strings.ToLower(strings.TrimSpace(st.ID))
			if id == "" {
				var err error
				if id, err = federation.NewUUID(); err != nil {
					return err
				}
			}
			if !federation.ValidUUID(id) || containsExact(ids, id) {
				return badInput("a step id is a UUID, once in the task")
			}
			if strings.TrimSpace(st.Title) == "" || len(st.Title) > 255 {
				return badInput("a step title is 1 to 255 bytes")
			}
			ids = append(ids, id)
			steps = append(steps, federation.TaskStep{ID: id, Title: st.Title, Done: st.IsDone})
		}
		r.steps = steps
	}
	if in.Categories != nil {
		categories := []string{}
		seen := map[string]bool{}
		for _, c := range *in.Categories {
			c = strings.TrimSpace(c)
			if c == "" || seen[strings.ToLower(c)] {
				continue
			}
			seen[strings.ToLower(c)] = true
			categories = append(categories, c)
		}
		if err := federation.ValidateCategories(categories); err != nil {
			return badInput("%v", err)
		}
		r.categories = categories
	}
	if in.Assignee.Set {
		r.assignee = ""
		if in.Assignee.Value != nil && strings.TrimSpace(*in.Assignee.Value) != "" {
			a := strings.ToLower(strings.TrimSpace(*in.Assignee.Value))
			if !contains(members, a) {
				return badInput("a task is assigned to a member of its list")
			}
			r.assignee = a
		}
	}
	if in.Position != nil {
		if math.IsNaN(*in.Position) || math.IsInf(*in.Position, 0) {
			return badInput("position is a number")
		}
		r.position = *in.Position
	}
	return nil
}

// writeRevision stores a task revision. The row is never changed afterwards
// (ADR 25).
func (s *Service) writeRevision(ctx context.Context, tx *sql.Tx, r *revision) error {
	var repeat any
	if r.repeat != nil {
		raw, err := json.Marshal(r.repeat)
		if err != nil {
			return fmt.Errorf("serialize repeat: %w", err)
		}
		repeat = string(raw)
	}
	if r.steps == nil {
		r.steps = []federation.TaskStep{}
	}
	steps, err := json.Marshal(r.steps)
	if err != nil {
		return fmt.Errorf("serialize steps: %w", err)
	}
	if r.categories == nil {
		r.categories = []string{}
	}
	categories, err := json.Marshal(r.categories)
	if err != nil {
		return fmt.Errorf("serialize categories: %w", err)
	}
	var due, doneAt, assignee any
	if r.assignee != "" {
		assignee = r.assignee
	}
	if r.due != nil {
		due = *r.due
	}
	if r.done && r.doneAt.Valid {
		doneAt = r.doneAt.Time
	}
	r.id, err = store.Insert(ctx, tx,
		`INSERT INTO "g_task_revision" ("g_task_id", "revision_id", "status", "title", "notes", "is_important", `+
			`"is_done", "done_at", "due_date", "repeat", "steps", "categories", "assignee", "position", "changed_at", `+
			`"changed_by", "created_at") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.gTaskID, strings.ToLower(r.revisionID), r.status, r.title, r.note, r.important, r.done, doneAt, due, repeat,
		string(steps), string(categories), assignee, r.position, r.changedAt, r.changedBy, s.db.Now())
	if err != nil {
		return fmt.Errorf("create task revision: %w", err)
	}
	return nil
}

// setMine writes the customer's own state of a task.
func (s *Service) setMine(ctx context.Context, tx *sql.Tx, customerID, mailboxID, gTaskID int64, in *TaskInput) error {
	if !in.own() {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO "task" ("customer_id", "mailbox_id", "g_task_id") VALUES (?,?,?) `+
			`ON CONFLICT ("mailbox_id", "g_task_id") DO NOTHING`, customerID, mailboxID, gTaskID); err != nil {
		return fmt.Errorf("create own task state: %w", err)
	}
	if in.MyDay.Set {
		var day, at any
		if in.MyDay.Value != nil && *in.MyDay.Value != "" {
			if !federation.IsDate(*in.MyDay.Value) {
				return badInput("myDay is a date YYYY-MM-DD")
			}
			day, at = *in.MyDay.Value, s.db.Now()
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE "task" SET "my_day" = ?, "my_day_at" = ? WHERE "mailbox_id" = ? AND "g_task_id" = ?`,
			day, at, mailboxID, gTaskID); err != nil {
			return fmt.Errorf("change My Day: %w", err)
		}
	}
	if in.RemindAt.Set {
		var at any
		if in.RemindAt.Value != nil {
			at = in.RemindAt.Value.UTC()
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE "task" SET "remind_at" = ?, "reminded_at" = NULL WHERE "mailbox_id" = ? AND "g_task_id" = ?`,
			at, mailboxID, gTaskID); err != nil {
			return fmt.Errorf("change reminder: %w", err)
		}
	}
	if in.RemindedAt.Set {
		var at any
		if in.RemindedAt.Value != nil {
			at = in.RemindedAt.Value.UTC()
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE "task" SET "reminded_at" = ? WHERE "mailbox_id" = ? AND "g_task_id" = ?`,
			at, mailboxID, gTaskID); err != nil {
			return fmt.Errorf("mark reminder shown: %w", err)
		}
	}
	return s.touch(ctx, tx, customerID, entityTask, gTaskID)
}

// CreateTask adds a task to a list the customer holds. A task the list
// already has under the same federation id is returned as it is, so that a
// client that lost the answer can ask again. A list the customer does not
// hold, or that is deleted, gives nil.
func (s *Service) CreateTask(ctx context.Context, customerID, listID int64, in TaskInput) (*Task, error) {
	if in.Title == nil {
		return nil, badInput("a task has a title")
	}
	fedID := in.FederationID
	if fedID != "" {
		var err error
		if fedID, err = checkFedID(fedID); err != nil {
			return nil, err
		}
	} else {
		var err error
		if fedID, err = federation.NewUUID(); err != nil {
			return nil, err
		}
	}
	revisionID, err := federation.NewUUID()
	if err != nil {
		return nil, err
	}
	var gTaskID int64
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		gTaskID = 0
		h, err := s.hold(ctx, tx, customerID, listID)
		if err != nil || h == nil || h.latest.status != statusActive {
			return err
		}
		gTaskID, err = s.createIn(ctx, tx, h, fedID, revisionID, &in, nil)
		return err
	})
	if err != nil || gTaskID == 0 {
		return nil, err
	}
	return s.getTask(ctx, customerID, listID, gTaskID)
}

// createIn writes a new task into a held list as its first revision, from
// base when it is a task moved from another list, and sends it to the other
// members' Domains.
func (s *Service) createIn(ctx context.Context, tx *sql.Tx, h *holding, fedID, revisionID string, in *TaskInput,
	base *revision) (int64, error) {
	held, err := store.SelectInt(ctx, tx, `SELECT "id" FROM "g_task" WHERE "federation_id" = ? LIMIT 1`, fedID)
	if err != nil {
		return 0, fmt.Errorf("look up task: %w", err)
	}
	if held != 0 {
		st, err := stateOf(ctx, tx, held)
		if err != nil {
			return 0, err
		}
		if st == nil || st.task.gListID != h.l.id {
			return 0, badInput("federationId names a task in another list")
		}
		return held, nil
	}
	at := s.changedAt(in)
	r := &revision{revisionID: revisionID, status: statusActive, changedAt: at, changedBy: h.self(),
		steps: []federation.TaskStep{}}
	if base != nil {
		b := *base
		b.revisionID, b.status, b.changedAt, b.changedBy = revisionID, statusActive, at, h.self()
		if !contains(h.latest.members, b.assignee) {
			b.assignee = "" // only a member of the list it moved to keeps it
		}
		r = &b
	}
	if in.Position == nil && base == nil {
		var highest sql.NullFloat64
		if err := tx.QueryRowContext(ctx,
			`SELECT MAX("g_task_revision"."position") FROM "g_task_revision" JOIN "g_task" `+
				`ON "g_task"."id" = "g_task_revision"."g_task_id" WHERE "g_task"."g_task_list_id" = ?`, h.l.id).
			Scan(&highest); err != nil {
			return 0, fmt.Errorf("look up the last position: %w", err)
		}
		if highest.Valid {
			r.position = highest.Float64 + 1
		}
	}
	if err := apply(r, in, at, h.latest.members); err != nil {
		return 0, err
	}
	created, _ := federation.ParseTimestamp(at)
	gTaskID, err := store.Insert(ctx, tx,
		`INSERT INTO "g_task" ("federation_id", "g_task_list_id", "created_by", "created_at") VALUES (?,?,?,?)`,
		fedID, h.l.id, h.self(), created)
	if err != nil {
		return 0, fmt.Errorf("create task: %w", err)
	}
	r.gTaskID = gTaskID
	if err := s.writeRevision(ctx, tx, r); err != nil {
		return 0, err
	}
	if err := s.setMine(ctx, tx, h.p.customerID, h.p.mailboxID, gTaskID, in); err != nil {
		return 0, err
	}
	if err := s.touchTask(ctx, tx, h.l.id, gTaskID); err != nil {
		return 0, err
	}
	t := taskRow{id: gTaskID, fedID: fedID, gListID: h.l.id, createdBy: h.self(), createdAt: created}
	return gTaskID, s.publishTask(ctx, tx, h.l, h.latest, t, r)
}

// taskHolding is a task as a customer holds it, through one of their lists.
type taskHolding struct {
	*holding
	st *state
}

// holdTask reads a task by its taskId through a list the customer holds.
// A task they do not hold, or that is deleted, is nil.
func (s *Service) holdTask(ctx context.Context, q store.Queryer, customerID, gTaskID int64) (*taskHolding, error) {
	st, err := stateOf(ctx, q, gTaskID)
	if err != nil || st == nil || st.deleted {
		return nil, err
	}
	ps, err := projectionsWhere(ctx, q, `"customer_id" = ? AND "g_task_list_id" = ? AND "deleted_at" IS NULL ORDER BY "id"`,
		customerID, st.task.gListID)
	if err != nil || len(ps) == 0 {
		return nil, err
	}
	h, err := s.holdingOf(ctx, q, ps[0])
	if err != nil || h == nil || h.latest.status != statusActive {
		return nil, err
	}
	return &taskHolding{holding: h, st: st}, nil
}

// getTask renders one task as the holder of a list sees it.
func (s *Service) getTask(ctx context.Context, customerID, listID, gTaskID int64) (*Task, error) {
	h, err := s.hold(ctx, s.db, customerID, listID)
	if err != nil || h == nil {
		return nil, err
	}
	st, err := stateOf(ctx, s.db, gTaskID)
	if err != nil || st == nil || st.task.gListID != h.l.id {
		return nil, err
	}
	mines, err := minesOf(ctx, s.db, h.p.mailboxID)
	if err != nil {
		return nil, err
	}
	t := render(st, h.p.id, mines[gTaskID], h.latest.members)
	return &t, nil
}

// UpdateTask changes a task. The customer's own fields change their own
// state; the others make a new revision every member sees, which shows only
// if it wins (RFC 16.4). With a ListID other than the task's, the task moves:
// it is deleted from its list and created anew in the other, and the answer
// is the new task (RFC 16.3). A task the customer does not hold gives nil.
func (s *Service) UpdateTask(ctx context.Context, customerID, gTaskID int64, in TaskInput) (*Task, error) {
	revisionID, err := federation.NewUUID()
	if err != nil {
		return nil, err
	}
	var listID, resultID int64
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		listID, resultID = 0, 0
		th, err := s.holdTask(ctx, tx, customerID, gTaskID)
		if err != nil || th == nil {
			return err
		}
		if in.ListID != 0 && in.ListID != th.p.id {
			return s.move(ctx, tx, customerID, th, &in, revisionID, &listID, &resultID)
		}
		listID, resultID = th.p.id, gTaskID
		if in.shared() {
			at := s.changedAt(&in)
			next := *th.st.win
			next.revisionID, next.changedAt, next.changedBy = revisionID, at, th.self()
			next.steps = append([]federation.TaskStep(nil), th.st.win.steps...)
			next.categories = append([]string(nil), th.st.win.categories...)
			if err := apply(&next, &in, at, th.latest.members); err != nil {
				return err
			}
			if err := s.writeRevision(ctx, tx, &next); err != nil {
				return err
			}
			if err := s.touchTask(ctx, tx, th.l.id, gTaskID); err != nil {
				return err
			}
			if err := s.publishTask(ctx, tx, th.l, th.latest, th.st.task, &next); err != nil {
				return err
			}
		}
		return s.setMine(ctx, tx, customerID, th.p.mailboxID, gTaskID, &in)
	})
	if err != nil || resultID == 0 {
		return nil, err
	}
	return s.getTask(ctx, customerID, listID, resultID)
}

// move deletes a task from its list and creates it anew in another list of
// the customer, with the customer's own state carried along.
func (s *Service) move(ctx context.Context, tx *sql.Tx, customerID int64, th *taskHolding, in *TaskInput,
	revisionID string, listID, resultID *int64) error {
	target, err := s.hold(ctx, tx, customerID, in.ListID)
	if err != nil || target == nil || target.latest.status != statusActive {
		return err
	}
	if err := s.deleteIn(ctx, tx, th, revisionID); err != nil {
		return err
	}
	mines, err := minesOf(ctx, tx, th.p.mailboxID)
	if err != nil {
		return err
	}
	carried := *in
	if m, ok := mines[th.st.task.id]; ok {
		if !carried.MyDay.Set && m.myDay.Valid {
			day := m.myDay.String
			carried.MyDay = Opt[string]{Set: true, Value: &day}
		}
		if !carried.RemindAt.Set && m.remindAt.Valid {
			at := m.remindAt.Time
			carried.RemindAt = Opt[time.Time]{Set: true, Value: &at}
		}
	}
	fedID, err := federation.NewUUID()
	if err != nil {
		return err
	}
	firstID, err := federation.NewUUID()
	if err != nil {
		return err
	}
	base := *th.st.win
	base.steps = append([]federation.TaskStep(nil), th.st.win.steps...)
	base.categories = append([]string(nil), th.st.win.categories...)
	newID, err := s.createIn(ctx, tx, target, fedID, firstID, &carried, &base)
	if err != nil {
		return err
	}
	*listID, *resultID = target.p.id, newID
	return nil
}

// DeleteTask deletes a task for every member of its list, by a revision
// that says so (RFC 16.4). It reports whether the customer held the task.
func (s *Service) DeleteTask(ctx context.Context, customerID, gTaskID int64) (bool, error) {
	revisionID, err := federation.NewUUID()
	if err != nil {
		return false, err
	}
	found := false
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		found = false
		th, err := s.holdTask(ctx, tx, customerID, gTaskID)
		if err != nil || th == nil {
			return err
		}
		found = true
		return s.deleteIn(ctx, tx, th, revisionID)
	})
	return found, err
}

func (s *Service) deleteIn(ctx context.Context, tx *sql.Tx, th *taskHolding, revisionID string) error {
	next := *th.st.win
	next.revisionID, next.status = revisionID, statusDeleted
	next.changedAt, next.changedBy = s.changedAt(&TaskInput{}), th.self()
	if err := s.writeRevision(ctx, tx, &next); err != nil {
		return err
	}
	if err := s.touchTask(ctx, tx, th.l.id, th.st.task.id); err != nil {
		return err
	}
	return s.publishTask(ctx, tx, th.l, th.latest, th.st.task, &next)
}
