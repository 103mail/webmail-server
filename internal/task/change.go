package task

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/103mail/webmail-server/internal/store"
)

// touch records that something changed for one customer.
func (s *Service) touch(ctx context.Context, tx *sql.Tx, customerID int64, entity string, refID int64) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO "task_change" ("customer_id", "entity", "ref_id", "created_at") VALUES (?,?,?,?)`,
		customerID, entity, refID, s.db.Now()); err != nil {
		return fmt.Errorf("record a %s change: %w", entity, err)
	}
	return nil
}

// touchList records a change of a list for every mailbox that holds it.
func (s *Service) touchList(ctx context.Context, tx *sql.Tx, gListID int64) error {
	ps, err := projectionsWhere(ctx, tx, `"g_task_list_id" = ? AND "deleted_at" IS NULL ORDER BY "id"`, gListID)
	if err != nil {
		return err
	}
	for _, p := range ps {
		if err := s.touch(ctx, tx, p.customerID, entityList, p.id); err != nil {
			return err
		}
	}
	return nil
}

// touchTask records a change of a task for every customer that holds its
// list, once each.
func (s *Service) touchTask(ctx context.Context, tx *sql.Tx, gListID, gTaskID int64) error {
	customers, err := store.SelectInts(ctx, tx,
		`SELECT DISTINCT "customer_id" FROM "task_list" WHERE "g_task_list_id" = ? AND "deleted_at" IS NULL `+
			`ORDER BY "customer_id"`, gListID)
	if err != nil {
		return fmt.Errorf("list holders of a list: %w", err)
	}
	for _, c := range customers {
		if err := s.touch(ctx, tx, c, entityTask, gTaskID); err != nil {
			return err
		}
	}
	return nil
}

// touchAllTasks records every task of a list as changed for one customer,
// who has just been given the list, so that a client syncing by the feed
// receives them.
func (s *Service) touchAllTasks(ctx context.Context, tx *sql.Tx, customerID, gListID int64) error {
	ids, err := store.SelectInts(ctx, tx,
		`SELECT "id" FROM "g_task" WHERE "g_task_list_id" = ? ORDER BY "id"`, gListID)
	if err != nil {
		return fmt.Errorf("list tasks of a list: %w", err)
	}
	for _, id := range ids {
		if err := s.touch(ctx, tx, customerID, entityTask, id); err != nil {
			return err
		}
	}
	return nil
}

// Changes returns every list, group and task that changed for the customer
// since the cursor, as each now is, whoever changed it and from whichever
// Domain. With since 0 it is everything the customer has, deleted things
// left out. More is true when more changes wait than one answer holds.
func (s *Service) Changes(ctx context.Context, customerID, since int64) (*Changes, error) {
	if since < 0 {
		return nil, badInput("since is a cursor, 0 or more")
	}
	if err := s.ensureDefault(ctx, customerID); err != nil {
		return nil, err
	}
	out := &Changes{Lists: []TaskList{}, Groups: []Group{}, Tasks: []Task{}}
	if since == 0 {
		return s.everything(ctx, customerID, out)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT "id", "entity", "ref_id" FROM "task_change" WHERE "customer_id" = ? AND "id" > ? ORDER BY "id" LIMIT ?`,
		customerID, since, s.pageSize+1)
	if err != nil {
		return nil, fmt.Errorf("read the change feed: %w", err)
	}
	type change struct {
		id     int64
		entity string
		ref    int64
	}
	var changes []change
	for rows.Next() {
		var c change
		if err := rows.Scan(&c.id, &c.entity, &c.ref); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan change: %w", err)
		}
		changes = append(changes, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the change feed: %w", err)
	}
	if len(changes) > s.pageSize {
		changes, out.More = changes[:s.pageSize], true
	}
	out.Cursor = since
	if len(changes) > 0 {
		out.Cursor = changes[len(changes)-1].id
	}

	seen := map[string]bool{}
	for _, c := range changes {
		key := fmt.Sprint(c.entity, c.ref)
		if seen[key] {
			continue
		}
		seen[key] = true
		switch c.entity {
		case entityList:
			l, err := s.listChange(ctx, customerID, c.ref)
			if err != nil {
				return nil, err
			}
			if l != nil {
				out.Lists = append(out.Lists, *l)
			}
		case entityGroup:
			g, err := groupOf(ctx, s.db, customerID, c.ref)
			if err != nil {
				return nil, err
			}
			if g != nil {
				out.Groups = append(out.Groups, *g)
			}
		case entityTask:
			tasks, err := s.taskChange(ctx, customerID, c.ref)
			if err != nil {
				return nil, err
			}
			out.Tasks = append(out.Tasks, tasks...)
		}
	}
	return out, nil
}

// everything is the whole state of a customer, with the cursor at the
// latest change, for a client that starts from nothing.
func (s *Service) everything(ctx context.Context, customerID int64, out *Changes) (*Changes, error) {
	cursor, err := store.SelectInt(ctx, s.db,
		`SELECT COALESCE(MAX("id"), 0) FROM "task_change" WHERE "customer_id" = ?`, customerID)
	if err != nil {
		return nil, fmt.Errorf("read the change feed: %w", err)
	}
	out.Cursor = cursor
	if out.Lists, err = s.ListLists(ctx, customerID); err != nil {
		return nil, err
	}
	if out.Groups, err = s.ListGroups(ctx, customerID); err != nil {
		return nil, err
	}
	for _, l := range out.Lists {
		tasks, err := s.ListTasks(ctx, customerID, []int64{l.ListID})
		if err != nil {
			return nil, err
		}
		out.Tasks = append(out.Tasks, tasks...)
	}
	return out, nil
}

// listChange is a list as the feed shows it. One the customer no longer
// holds, or that is deleted, carries only what names it, so that nothing of
// it after the customer left is shown to them.
func (s *Service) listChange(ctx context.Context, customerID, listID int64) (*TaskList, error) {
	ps, err := projectionsWhere(ctx, s.db, `"customer_id" = ? AND "id" = ?`, customerID, listID)
	if err != nil || len(ps) == 0 {
		return nil, err
	}
	p := ps[0]
	l, err := loadList(ctx, s.db, p.gListID)
	if err != nil || l == nil {
		return nil, err
	}
	if p.deletedAt.Valid {
		return &TaskList{ListID: p.id, MailboxID: p.mailboxID, FederationID: l.fedID, OwnerEmail: l.owner,
			Members: []Member{}, Deleted: true, CreatedAt: rfc3339(p.createdAt)}, nil
	}
	h, err := s.holdingOf(ctx, s.db, p)
	if err != nil || h == nil {
		return nil, err
	}
	out, err := s.renderList(ctx, s.db, h)
	if err != nil {
		return nil, err
	}
	out.Deleted = h.latest.status == statusDeleted
	return &out, nil
}

// taskChange is a task as the feed shows it, once for each list of the
// customer it is in. In a list they no longer hold it is shown deleted.
func (s *Service) taskChange(ctx context.Context, customerID, gTaskID int64) ([]Task, error) {
	st, err := stateOf(ctx, s.db, gTaskID)
	if err != nil || st == nil {
		return nil, err
	}
	ps, err := projectionsWhere(ctx, s.db, `"customer_id" = ? AND "g_task_list_id" = ? ORDER BY "id"`,
		customerID, st.task.gListID)
	if err != nil {
		return nil, err
	}
	members, err := membersOf(ctx, s.db, st.task.gListID)
	if err != nil {
		return nil, err
	}
	var out []Task
	for _, p := range ps {
		mines, err := minesOf(ctx, s.db, p.mailboxID)
		if err != nil {
			return nil, err
		}
		t := render(st, p.id, mines[gTaskID], members)
		if p.deletedAt.Valid {
			t = Task{TaskID: gTaskID, ListID: p.id, FederationID: st.task.fedID, Steps: []Step{}, Categories: []string{},
				Deleted: true}
		}
		out = append(out, t)
	}
	return out, nil
}
