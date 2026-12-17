package task

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/103mail/webmail-server/internal/store"
)

// NewGroup is the input for creating a group of lists.
type NewGroup struct {
	Name     string
	Position *float64
}

// GroupChange is what a customer changes about a group. A nil field stays
// as it is.
type GroupChange struct {
	Name      *string
	Position  *float64
	Collapsed *bool
}

// groupOf reads one of a customer's groups, deleted or not; nil when they
// have no such group.
func groupOf(ctx context.Context, q store.Queryer, customerID, groupID int64) (*Group, error) {
	var g Group
	var deleted sql.NullTime
	err := q.QueryRowContext(ctx,
		`SELECT "id", "name", "position", "collapsed", "deleted_at" FROM "task_group" WHERE "customer_id" = ? AND "id" = ? LIMIT 1`,
		customerID, groupID).Scan(&g.GroupID, &g.Name, &g.Position, &g.Collapsed, &deleted)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look up group: %w", err)
	}
	g.Deleted = deleted.Valid
	return &g, nil
}

// ListGroups returns the customer's groups of lists, in their order.
func (s *Service) ListGroups(ctx context.Context, customerID int64) ([]Group, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT "id", "name", "position", "collapsed" FROM "task_group" WHERE "customer_id" = ? AND "deleted_at" IS NULL `+
			`ORDER BY "position", "id"`, customerID)
	if err != nil {
		return nil, fmt.Errorf("list groups: %w", err)
	}
	defer rows.Close()
	out := []Group{}
	for rows.Next() {
		var g Group
		if err := rows.Scan(&g.GroupID, &g.Name, &g.Position, &g.Collapsed); err != nil {
			return nil, fmt.Errorf("scan group: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// CreateGroup creates a group of lists for the customer.
func (s *Service) CreateGroup(ctx context.Context, customerID int64, in NewGroup) (*Group, error) {
	if err := checkName(in.Name); err != nil {
		return nil, err
	}
	var id int64
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		position := 0.0
		var err error
		if in.Position != nil {
			position = *in.Position
		} else if position, err = nextPosition(ctx, tx, `"task_group"`, customerID); err != nil {
			return err
		}
		if id, err = store.Insert(ctx, tx,
			`INSERT INTO "task_group" ("customer_id", "name", "position", "created_at") VALUES (?,?,?,?)`,
			customerID, in.Name, position, s.db.Now()); err != nil {
			return fmt.Errorf("create group: %w", err)
		}
		return s.touch(ctx, tx, customerID, entityGroup, id)
	})
	if err != nil {
		return nil, err
	}
	return groupOf(ctx, s.db, customerID, id)
}

// UpdateGroup changes a group. A group the customer does not have, or
// deleted, gives nil.
func (s *Service) UpdateGroup(ctx context.Context, customerID, groupID int64, ch GroupChange) (*Group, error) {
	if ch.Name != nil {
		if err := checkName(*ch.Name); err != nil {
			return nil, err
		}
	}
	found := false
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		g, err := groupOf(ctx, tx, customerID, groupID)
		if err != nil || g == nil || g.Deleted {
			return err
		}
		found = true
		set, args := []string{}, []any{}
		if ch.Name != nil {
			set, args = append(set, `"name" = ?`), append(args, *ch.Name)
		}
		if ch.Position != nil {
			set, args = append(set, `"position" = ?`), append(args, *ch.Position)
		}
		if ch.Collapsed != nil {
			set, args = append(set, `"collapsed" = ?`), append(args, *ch.Collapsed)
		}
		if len(set) == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE "task_group" SET `+strings.Join(set, ", ")+` WHERE "id" = ?`,
			append(args, groupID)...); err != nil {
			return fmt.Errorf("change group: %w", err)
		}
		return s.touch(ctx, tx, customerID, entityGroup, groupID)
	})
	if err != nil || !found {
		return nil, err
	}
	return groupOf(ctx, s.db, customerID, groupID)
}

// DeleteGroup ungroups a group: it is gone, and its lists stay, outside any
// group. It reports whether the customer had the group.
func (s *Service) DeleteGroup(ctx context.Context, customerID, groupID int64) (bool, error) {
	found := false
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		g, err := groupOf(ctx, tx, customerID, groupID)
		if err != nil || g == nil || g.Deleted {
			return err
		}
		found = true
		if _, err := tx.ExecContext(ctx, `UPDATE "task_group" SET "deleted_at" = ? WHERE "id" = ?`,
			s.db.Now(), groupID); err != nil {
			return fmt.Errorf("delete group: %w", err)
		}
		lists, err := store.SelectInts(ctx, tx,
			`SELECT "id" FROM "task_list" WHERE "customer_id" = ? AND "task_group_id" = ? ORDER BY "id"`, customerID, groupID)
		if err != nil {
			return fmt.Errorf("list grouped lists: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE "task_list" SET "task_group_id" = NULL WHERE "customer_id" = ? AND "task_group_id" = ?`,
			customerID, groupID); err != nil {
			return fmt.Errorf("ungroup lists: %w", err)
		}
		for _, id := range lists {
			if err := s.touch(ctx, tx, customerID, entityList, id); err != nil {
				return err
			}
		}
		return s.touch(ctx, tx, customerID, entityGroup, groupID)
	})
	return found, err
}
