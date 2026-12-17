package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/103mail/webmail-server/internal/federation"
	"github.com/103mail/webmail-server/internal/store"
)

// NewList is the input for creating a list.
type NewList struct {
	Name string
	// FederationID is the UUID a client chose for the list, so that a
	// request repeated after its answer was lost creates nothing new.
	FederationID string
	GroupID      int64
	Position     *float64
	Theme        int
}

// ListChange is what a customer changes about a list. A nil field stays as
// it is. Name renames it for every member, and only the owner can; the rest
// are the customer's own. A GroupID of 0 takes the list out of its group.
type ListChange struct {
	Name          *string
	GroupID       *int64
	Position      *float64
	Theme         *int
	SortBy        *string
	SortReverse   *bool
	HideCompleted *bool
}

// The orders a list can be sorted in, the empty one by hand.
var sortOrders = []string{"", "importance", "due", "myday", "title", "created"}

func checkName(name string) error {
	if strings.TrimSpace(name) == "" || len(name) > 255 {
		return badInput("a name is 1 to 255 bytes")
	}
	return nil
}

// checkFedID reads a federation id a client chose, which is a UUID.
func checkFedID(v string) (string, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	if !federation.ValidUUID(v) {
		return "", badInput("federationId is not a UUID")
	}
	return v, nil
}

// CreateList creates a list in a mailbox of the customer, owned by the
// mailbox's default address and shared with nobody yet. A list the mailbox
// already holds under the same federation id is returned as it is. A mailbox
// the customer does not have gives nil.
func (s *Service) CreateList(ctx context.Context, customerID, mailboxID int64, in NewList) (*TaskList, error) {
	if err := checkName(in.Name); err != nil {
		return nil, err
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
	owner, err := identityOf(ctx, s.db, customerID, mailboxID)
	if err != nil || owner.email == "" {
		return nil, err
	}
	var listID int64
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		listID, err = s.createListIn(ctx, tx, customerID, mailboxID, owner, fedID, in)
		return err
	})
	if err != nil || listID == 0 {
		return nil, err
	}
	return s.GetList(ctx, customerID, listID)
}

// createListIn creates a list owned by a mailbox, or finds the one it
// already holds under the same federation id.
func (s *Service) createListIn(ctx context.Context, tx *sql.Tx, customerID, mailboxID int64, owner identity, fedID string,
	in NewList) (int64, error) {
	held, err := listByFedID(ctx, tx, fedID)
	if err != nil {
		return 0, err
	}
	if held != nil {
		ps, err := projectionsWhere(ctx, tx, `"mailbox_id" = ? AND "g_task_list_id" = ? AND "deleted_at" IS NULL`,
			mailboxID, held.id)
		if err != nil {
			return 0, err
		}
		if len(ps) == 0 || ps[0].customerID != customerID {
			return 0, badInput("federationId names another list")
		}
		return ps[0].id, nil
	}
	if in.GroupID != 0 {
		if g, err := groupOf(ctx, tx, customerID, in.GroupID); err != nil || g == nil || g.Deleted {
			if err != nil {
				return 0, err
			}
			return 0, badInput("no such group")
		}
	}
	now := s.db.Now()
	gListID, err := store.Insert(ctx, tx,
		`INSERT INTO "g_task_list" ("federation_id", "owner_email", "owner_name", "created_at") VALUES (?,?,?,?)`,
		fedID, owner.email, owner.name, now)
	if err != nil {
		return 0, fmt.Errorf("create list: %w", err)
	}
	r := &listRevision{number: 1, status: statusActive, name: in.Name, changedAt: now, members: []string{owner.email}}
	if err := writeListRevision(ctx, tx, gListID, r, now); err != nil {
		return 0, err
	}
	position := 0.0
	if in.Position != nil {
		position = *in.Position
	} else if position, err = nextPosition(ctx, tx, `"task_list"`, customerID); err != nil {
		return 0, err
	}
	var group any
	if in.GroupID != 0 {
		group = in.GroupID
	}
	listID, err := store.Insert(ctx, tx,
		`INSERT INTO "task_list" ("customer_id", "mailbox_id", "g_task_list_id", "task_group_id", "position", `+
			`"theme", "created_at") VALUES (?,?,?,?,?,?,?)`,
		customerID, mailboxID, gListID, group, position, in.Theme, now)
	if err != nil {
		return 0, fmt.Errorf("create task list: %w", err)
	}
	return listID, s.touch(ctx, tx, customerID, entityList, listID)
}

// defaultListName is what the default list is called when it is made.
const defaultListName = "Tasks"

// errClaimed says another request made the default list first.
var errClaimed = errors.New("the default list was made by another request")

// ensureDefault makes the customer's default list, named Tasks and owned by
// their default mailbox, the first time they ask for their lists. The list
// is claimed on the customer row by a conditional update in the same
// transaction, so of two clients asking at once only one list stays (ADR
// 25). A customer without a default mailbox gets none.
func (s *Service) ensureDefault(ctx context.Context, customerID int64) error {
	var have, mailboxID sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT "default_task_list_id", "default_mailbox_id" FROM "customer" WHERE "id" = ?`, customerID).
		Scan(&have, &mailboxID)
	if err == sql.ErrNoRows || (err == nil && (have.Valid || !mailboxID.Valid)) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up the default list: %w", err)
	}
	owner, err := identityOf(ctx, s.db, customerID, mailboxID.Int64)
	if err != nil || owner.email == "" {
		return err
	}
	fedID, err := federation.NewUUID()
	if err != nil {
		return err
	}
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		listID, err := s.createListIn(ctx, tx, customerID, mailboxID.Int64, owner, fedID, NewList{Name: defaultListName})
		if err != nil {
			return err
		}
		n, err := store.Affected(ctx, tx,
			`UPDATE "customer" SET "default_task_list_id" = ? WHERE "id" = ? AND "default_task_list_id" IS NULL`,
			listID, customerID)
		if err != nil {
			return fmt.Errorf("claim the default list: %w", err)
		}
		if n == 0 {
			return errClaimed
		}
		return nil
	})
	if errors.Is(err, errClaimed) {
		return nil
	}
	return err
}

// GetList returns one list as the customer holds it, nil when they do not.
func (s *Service) GetList(ctx context.Context, customerID, listID int64) (*TaskList, error) {
	h, err := s.hold(ctx, s.db, customerID, listID)
	if err != nil || h == nil {
		return nil, err
	}
	out, err := s.renderList(ctx, s.db, h)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// nextPosition is one past the highest position of a customer's lists or
// groups, so that a new one goes last.
func nextPosition(ctx context.Context, q store.Queryer, table string, customerID int64) (float64, error) {
	var highest sql.NullFloat64
	if err := q.QueryRowContext(ctx, `SELECT MAX("position") FROM `+table+` WHERE "customer_id" = ?`, customerID).
		Scan(&highest); err != nil {
		return 0, fmt.Errorf("look up the last position: %w", err)
	}
	if !highest.Valid {
		return 1, nil
	}
	return highest.Float64 + 1, nil
}

// writeListRevision stores a revision with its members. The rows are never
// changed afterwards (ADR 25).
func writeListRevision(ctx context.Context, tx *sql.Tx, gListID int64, r *listRevision, now time.Time) error {
	var err error
	r.id, err = store.Insert(ctx, tx,
		`INSERT INTO "g_task_list_revision" ("g_task_list_id", "revision", "status", "name", "changed_at", "created_at") `+
			`VALUES (?,?,?,?,?,?)`, gListID, r.number, r.status, r.name, r.changedAt, now)
	if err != nil {
		return fmt.Errorf("create list revision: %w", err)
	}
	var seen []string
	for _, m := range r.members {
		m = store.Address(m)
		if m == "" || contains(seen, m) {
			continue
		}
		seen = append(seen, m)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO "g_task_list_member" ("g_task_list_revision_id", "email") VALUES (?,?)`, r.id, m); err != nil {
			return fmt.Errorf("add member %s: %w", m, err)
		}
	}
	r.members = seen
	return nil
}

// project gives an address with an account here its copy of a list. With
// revive it brings back a copy that was deleted, which a revision that adds
// the address again does. It reports whether the copy is new to its holder,
// who then is given every task of the list in their feed.
func (s *Service) project(ctx context.Context, tx *sql.Tx, gListID int64, address string, revive bool) (bool, error) {
	mailboxID, err := store.SelectInt(ctx, tx, `SELECT "mailbox_id" FROM "alias" WHERE "email" = ? LIMIT 1`, address)
	if err != nil {
		return false, fmt.Errorf("look up member mailbox: %w", err)
	}
	if mailboxID == 0 {
		return false, nil
	}
	customerID, err := store.SelectInt(ctx, tx, `SELECT "customer_id" FROM "mailbox" WHERE "id" = ? LIMIT 1`, mailboxID)
	if err != nil || customerID == 0 {
		return false, err
	}
	ps, err := projectionsWhere(ctx, tx, `"mailbox_id" = ? AND "g_task_list_id" = ?`, mailboxID, gListID)
	if err != nil {
		return false, err
	}
	var listID int64
	switch {
	case len(ps) == 0:
		position, err := nextPosition(ctx, tx, `"task_list"`, customerID)
		if err != nil {
			return false, err
		}
		if listID, err = store.Insert(ctx, tx,
			`INSERT INTO "task_list" ("customer_id", "mailbox_id", "g_task_list_id", "position", "created_at") `+
				`VALUES (?,?,?,?,?)`, customerID, mailboxID, gListID, position, s.db.Now()); err != nil {
			return false, fmt.Errorf("create task list: %w", err)
		}
	case ps[0].deletedAt.Valid && revive:
		listID = ps[0].id
		if _, err := tx.ExecContext(ctx, `UPDATE "task_list" SET "deleted_at" = NULL WHERE "id" = ?`, listID); err != nil {
			return false, fmt.Errorf("restore task list: %w", err)
		}
	default:
		return false, nil
	}
	if err := s.touch(ctx, tx, customerID, entityList, listID); err != nil {
		return false, err
	}
	return true, s.touchAllTasks(ctx, tx, customerID, gListID)
}

// deactivate takes a list out of view of the mailboxes an address is in, or
// with no address of every mailbox, and records the change for each.
func (s *Service) deactivate(ctx context.Context, tx *sql.Tx, gListID int64, address string) error {
	where := `"g_task_list_id" = ? AND "deleted_at" IS NULL`
	args := []any{gListID}
	if address != "" {
		where += ` AND "mailbox_id" IN (SELECT "mailbox_id" FROM "alias" WHERE "email" = ?)`
		args = append(args, address)
	}
	ps, err := projectionsWhere(ctx, tx, where, args...)
	if err != nil {
		return err
	}
	for _, p := range ps {
		if err := s.deactivateOne(ctx, tx, p); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) deactivateOne(ctx context.Context, tx *sql.Tx, p *projection) error {
	if _, err := tx.ExecContext(ctx, `UPDATE "task_list" SET "deleted_at" = ? WHERE "id" = ? AND "deleted_at" IS NULL`,
		s.db.Now(), p.id); err != nil {
		return fmt.Errorf("remove task list: %w", err)
	}
	return s.touch(ctx, tx, p.customerID, entityList, p.id)
}

// revise stacks a new revision written by the owner's Domain on the latest
// one, shows it to the members here and sends it to the others (RFC 16.2,
// 16.5). removed are the addresses it takes out, which are told so; added
// are the ones it brings in, who get the tasks.
func (s *Service) revise(ctx context.Context, tx *sql.Tx, l *listRow, prev *listRevision, next *listRevision,
	removed, added []string) error {
	now := s.db.Now()
	next.number, next.changedAt = prev.number+1, now
	if err := writeListRevision(ctx, tx, l.id, next, now); err != nil {
		return err
	}
	if err := s.show(ctx, tx, l, prev, next, removed); err != nil {
		return err
	}
	return s.publishList(ctx, tx, l, next, removed, added)
}

// show applies a revision to the projections of the members here: a new
// member gets the list, a removed one loses it, and a deleted list is gone
// for everyone. Someone already listed keeps whatever they did with their
// copy, so a member who left is not brought back by a revision that crossed
// their leaving.
func (s *Service) show(ctx context.Context, tx *sql.Tx, l *listRow, prev, next *listRevision, removed []string) error {
	if next.status == statusDeleted {
		if err := s.touchList(ctx, tx, l.id); err != nil {
			return err
		}
		return s.deactivate(ctx, tx, l.id, "")
	}
	for _, m := range next.members {
		if s.remote(m) {
			continue
		}
		added := prev == nil || !contains(prev.members, m)
		if _, err := s.project(ctx, tx, l.id, m, added); err != nil {
			return err
		}
	}
	for _, m := range removed {
		if !s.remote(m) {
			if err := s.deactivate(ctx, tx, l.id, m); err != nil {
				return err
			}
		}
	}
	return s.touchList(ctx, tx, l.id)
}

// UpdateList changes a list: its name for every member, which only the owner
// can, and the customer's own settings for it. A list the customer does not
// hold gives nil.
func (s *Service) UpdateList(ctx context.Context, customerID, listID int64, ch ListChange) (*TaskList, error) {
	if ch.Name != nil {
		if err := checkName(*ch.Name); err != nil {
			return nil, err
		}
	}
	if ch.SortBy != nil && !containsExact(sortOrders, *ch.SortBy) {
		return nil, badInput("sortBy is one of %s", strings.Join(sortOrders[1:], ", "))
	}
	found := false
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		found = false
		h, err := s.hold(ctx, tx, customerID, listID)
		if err != nil || h == nil {
			return err
		}
		found = true
		if ch.Name != nil && *ch.Name != h.latest.name {
			if !s.isOwner(h) {
				return ErrNotOwner
			}
			next := *h.latest
			next.name = *ch.Name
			next.members = append([]string(nil), h.latest.members...)
			if err := s.revise(ctx, tx, h.l, h.latest, &next, nil, nil); err != nil {
				return err
			}
		}
		set, args := []string{}, []any{}
		if ch.GroupID != nil {
			var group any
			if *ch.GroupID != 0 {
				g, err := groupOf(ctx, tx, customerID, *ch.GroupID)
				if err != nil {
					return err
				}
				if g == nil || g.Deleted {
					return badInput("no such group")
				}
				group = *ch.GroupID
			}
			set, args = append(set, `"task_group_id" = ?`), append(args, group)
		}
		if ch.Position != nil {
			set, args = append(set, `"position" = ?`), append(args, *ch.Position)
		}
		if ch.Theme != nil {
			set, args = append(set, `"theme" = ?`), append(args, *ch.Theme)
		}
		if ch.SortBy != nil {
			set, args = append(set, `"sort_by" = ?`), append(args, *ch.SortBy)
		}
		if ch.SortReverse != nil {
			set, args = append(set, `"sort_reverse" = ?`), append(args, *ch.SortReverse)
		}
		if ch.HideCompleted != nil {
			set, args = append(set, `"hide_completed" = ?`), append(args, *ch.HideCompleted)
		}
		if len(set) == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE "task_list" SET `+strings.Join(set, ", ")+` WHERE "id" = ?`,
			append(args, listID)...); err != nil {
			return fmt.Errorf("change task list: %w", err)
		}
		return s.touch(ctx, tx, customerID, entityList, listID)
	})
	if err != nil || !found {
		return nil, err
	}
	return s.GetList(ctx, customerID, listID)
}

// DeleteList deletes a list for every member when the owner deletes it, by
// a revision that says so (RFC 16.2). Anyone else leaves it: it is gone for
// them at once, and the owner's Domain removes them for the others (RFC
// 16.5). It reports whether the customer held the list.
func (s *Service) DeleteList(ctx context.Context, customerID, listID int64) (bool, error) {
	found := false
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		found = false
		h, err := s.hold(ctx, tx, customerID, listID)
		if err != nil || h == nil {
			return err
		}
		found = true
		if s.isOwner(h) {
			def, err := store.SelectInt(ctx, tx,
				`SELECT COALESCE("default_task_list_id", 0) FROM "customer" WHERE "id" = ?`, customerID)
			if err != nil {
				return fmt.Errorf("look up the default list: %w", err)
			}
			if def == h.p.id {
				return badInput("the default list is not deleted")
			}
			next := *h.latest
			next.status = statusDeleted
			next.members = append([]string(nil), h.latest.members...)
			return s.revise(ctx, tx, h.l, h.latest, &next, nil, nil)
		}
		return s.leave(ctx, tx, h)
	})
	return found, err
}

// leave takes a member out of a list someone else owns. On the owner's
// Domain, here or elsewhere, the owner's next revision leaves them out.
func (s *Service) leave(ctx context.Context, tx *sql.Tx, h *holding) error {
	member := h.self()
	if err := s.deactivateOne(ctx, tx, h.p); err != nil {
		return err
	}
	if !contains(h.latest.members, member) || h.latest.status != statusActive {
		return nil
	}
	if !s.remote(h.l.owner) {
		next := *h.latest
		next.members = without(h.latest.members, []string{member})
		return s.revise(ctx, tx, h.l, h.latest, &next, []string{member}, nil)
	}
	origin, ok := s.fed.OriginFor(member)
	if !ok {
		return fmt.Errorf("cannot leave as %s: it is not on a Domain hosted here", member)
	}
	return s.fed.EnqueueTaskLeave(ctx, tx, federation.TaskLeaveOutbound{
		PeerDomain:   federation.DomainOf(h.l.owner),
		OriginDomain: origin.Domain,
		ListFedID:    h.l.fedID,
		OwnerEmail:   h.l.owner,
		MemberEmail:  member,
		LeftAt:       s.db.Now(),
		RelatedID:    h.l.id,
	})
}

// AddMember shares a list with an address, by a revision that lists it.
// Only the owner shares (RFC 16.5). An address the list cannot reach, on a
// Domain without tasks or on none, or a local address nobody has, is not
// added, and the owner is told in their inbox (RFC 16.1). It reports whether
// the address is a member now, and the list as it is.
func (s *Service) AddMember(ctx context.Context, customerID, listID int64, email string) (bool, *TaskList, error) {
	email = store.Address(email)
	if !validAddress(email) || federation.IsMailerDaemon(email) {
		return false, nil, badInput("%q is not an address", email)
	}
	h, err := s.hold(ctx, s.db, customerID, listID)
	if err != nil || h == nil {
		return false, nil, err
	}
	if !s.isOwner(h) {
		return false, nil, ErrNotOwner
	}
	if h.latest.status != statusActive {
		return false, nil, nil
	}
	if !contains(h.latest.members, email) {
		if _, unreachable := s.reachable(ctx, []string{email}); len(unreachable) > 0 {
			s.tellUnreachable(ctx, h.l.owner, h.latest.name, unreachable)
			list, err := s.GetList(ctx, customerID, listID)
			return false, list, err
		}
		err = s.db.Tx(ctx, func(tx *sql.Tx) error {
			h, err := s.hold(ctx, tx, customerID, listID)
			if err != nil || h == nil || contains(h.latest.members, email) {
				return err
			}
			next := *h.latest
			next.members = append(append([]string(nil), h.latest.members...), email)
			return s.revise(ctx, tx, h.l, h.latest, &next, nil, []string{email})
		})
		if err != nil {
			return false, nil, err
		}
	}
	list, err := s.GetList(ctx, customerID, listID)
	return list != nil, list, err
}

// RemoveMember takes an address out of a list by a revision that leaves it
// out and names it as removed, which its Domain receives so that the list
// is gone for them (RFC 16.5). Only the owner removes, and not themselves.
func (s *Service) RemoveMember(ctx context.Context, customerID, listID int64, email string) (bool, error) {
	email = store.Address(email)
	found := false
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		found = false
		h, err := s.hold(ctx, tx, customerID, listID)
		if err != nil || h == nil {
			return err
		}
		found = true
		if !s.isOwner(h) {
			return ErrNotOwner
		}
		if email == h.l.owner {
			return badInput("the owner cannot be removed from their own list")
		}
		if !contains(h.latest.members, email) {
			return badInput("%s is not a member", email)
		}
		next := *h.latest
		next.members = without(h.latest.members, []string{email})
		return s.revise(ctx, tx, h.l, h.latest, &next, []string{email}, nil)
	})
	return found, err
}

type identity struct{ email, name string }

// identityOf is the default address of a customer's mailbox, which owns the
// lists made in it.
func identityOf(ctx context.Context, q store.Queryer, customerID, mailboxID int64) (identity, error) {
	var id identity
	var name sql.NullString
	err := q.QueryRowContext(ctx,
		`SELECT "alias"."email", "alias"."name" FROM "mailbox" JOIN "alias" ON "alias"."id" = "mailbox"."default_alias_id" `+
			`WHERE "mailbox"."customer_id" = ? AND "mailbox"."id" = ? AND "mailbox"."deleted_at" IS NULL LIMIT 1`,
		customerID, mailboxID).Scan(&id.email, &name)
	if err == sql.ErrNoRows {
		return identity{}, nil
	}
	if err != nil {
		return identity{}, fmt.Errorf("look up owner alias: %w", err)
	}
	id.email, id.name = store.Address(id.email), name.String
	return id, nil
}

func hasAccount(ctx context.Context, q store.Queryer, address string) (bool, error) {
	n, err := store.SelectInt(ctx, q, `SELECT COUNT(*) FROM "alias" WHERE "email" = ?`, address)
	if err != nil {
		return false, fmt.Errorf("look up recipient: %w", err)
	}
	return n > 0, nil
}

// validAddress is the shallow addr-spec check the API applies: one @, a
// local part, and a domain with a dot.
func validAddress(address string) bool {
	at := strings.Index(address, "@")
	return at > 0 && at == strings.LastIndex(address, "@") && strings.Contains(address[at+1:], ".") &&
		!strings.ContainsAny(address, " \t\r\n") && len(address) <= 255
}

func containsExact(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
