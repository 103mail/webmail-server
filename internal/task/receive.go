package task

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/103mail/webmail-server/internal/federation"
	"github.com/103mail/webmail-server/internal/store"
)

// aheadLimit is how far ahead of this Server's clock a received changed_at
// may count. One further ahead is stored with the time it arrived (RFC
// 16.4).
const aheadLimit = 5 * time.Minute

// DeliverTaskList stores a list revision accepted from the owner's Domain,
// satisfying federation.TaskDeliverer.
//
// Every revision is kept, in its place: one that arrives late is stored and
// changes nothing shown, since what is shown is the highest held (RFC 16.2).
// A list not held yet is created for those recipients that are members. A
// recipient the highest revision removes, or a list it deletes, is gone from
// their view. It returns how many recipients have an account here, and the
// ones that do not.
func (s *Service) DeliverTaskList(ctx context.Context, in federation.TaskListInbound) (int, []string, error) {
	changedAt, err := federation.ParseTimestamp(in.TaskList.ChangedAt)
	if err != nil {
		return 0, nil, err
	}
	var delivered int
	var refused []string
	err = s.db.Tx(ctx, func(tx *sql.Tx) error {
		delivered, refused = 0, nil
		l, err := s.inboundList(ctx, tx, in.TaskList)
		if err != nil {
			return err
		}
		prev, err := latestRevision(ctx, tx, l.id)
		if err != nil {
			return err
		}
		held, err := store.SelectInt(ctx, tx,
			`SELECT COUNT(*) FROM "g_task_list_revision" WHERE "g_task_list_id" = ? AND "revision" = ?`,
			l.id, in.TaskList.Revision)
		if err != nil {
			return fmt.Errorf("look up list revision: %w", err)
		}
		next := &listRevision{number: in.TaskList.Revision, status: in.TaskList.Status, name: in.TaskList.Name,
			changedAt: changedAt, members: in.TaskList.Members}
		if held == 0 {
			if err := writeListRevision(ctx, tx, l.id, next, s.db.Now()); err != nil {
				return err
			}
		}
		highest := prev == nil || in.TaskList.Revision > prev.number

		for _, address := range in.Recipients {
			has, err := hasAccount(ctx, tx, address)
			if err != nil {
				return err
			}
			if !has {
				refused = append(refused, address)
				continue
			}
			delivered++
			if !highest {
				continue
			}
			switch {
			case next.status == statusDeleted:
			case contains(next.members, address):
				added := prev == nil || !contains(prev.members, address)
				if _, err := s.project(ctx, tx, l.id, address, added); err != nil {
					return err
				}
			default:
				if err := s.deactivate(ctx, tx, l.id, address); err != nil {
					return err
				}
			}
		}
		if !highest {
			return nil
		}
		if next.status == statusDeleted {
			if err := s.touchList(ctx, tx, l.id); err != nil {
				return err
			}
			return s.deactivate(ctx, tx, l.id, "")
		}
		return s.touchList(ctx, tx, l.id)
	})
	return delivered, refused, err
}

// inboundList finds the list a revision is for, or creates it. A list held
// here under another owner is refused, so that no Domain but the owner's can
// change it (RFC 16.2).
func (s *Service) inboundList(ctx context.Context, tx *sql.Tx, w federation.TaskList) (*listRow, error) {
	l, err := listByFedID(ctx, tx, w.FederationID)
	if err != nil {
		return nil, err
	}
	if l != nil {
		if !strings.EqualFold(l.owner, w.Owner.Email) {
			return nil, fmt.Errorf("list %s is owned by %s: %w", w.FederationID, l.owner, federation.ErrWrongOwner)
		}
		return l, nil
	}
	l = &listRow{fedID: w.FederationID, owner: strings.ToLower(w.Owner.Email), ownerName: w.Owner.Name,
		createdAt: s.db.Now()}
	if l.id, err = store.Insert(ctx, tx,
		`INSERT INTO "g_task_list" ("federation_id", "owner_email", "owner_name", "created_at") VALUES (?,?,?,?)`,
		l.fedID, l.owner, l.ownerName, l.createdAt); err != nil {
		return nil, fmt.Errorf("create list: %w", err)
	}
	return l, nil
}

// UndeliveredTaskList lists the recipients of a list revision that have no
// account here, which is what its first delivery refused (RFC 5.4).
func (s *Service) UndeliveredTaskList(ctx context.Context, in federation.TaskListInbound) ([]string, error) {
	var refused []string
	for _, address := range in.Recipients {
		has, err := hasAccount(ctx, s.db, address)
		if err != nil {
			return nil, err
		}
		if !has {
			refused = append(refused, address)
		}
	}
	return refused, nil
}

// ReceiveTask stores a task revision from a member's Domain, or from the
// owner's Domain as history (RFC 16.6). A task for a list not held, or from
// someone the held revision does not list yet, is refused as not_a_member:
// the revision that adds them may still be on its way. One from someone a
// later revision removed changes nothing. A task for a deleted list, or for
// one from which every recipient was removed, is refused as list_deleted.
func (s *Service) ReceiveTask(ctx context.Context, in federation.TaskInbound) error {
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		l, err := listByFedID(ctx, tx, in.ListFedID)
		if err != nil {
			return err
		}
		if l == nil {
			return fmt.Errorf("list %s is not held here: %w", in.ListFedID, federation.ErrNotMember)
		}
		if !strings.EqualFold(l.owner, in.OwnerEmail) {
			return fmt.Errorf("list %s is owned by %s: %w", in.ListFedID, l.owner, federation.ErrWrongOwner)
		}
		latest, err := latestRevision(ctx, tx, l.id)
		if err != nil {
			return err
		}
		if latest == nil {
			return fmt.Errorf("list %s has no revision here: %w", in.ListFedID, federation.ErrNotMember)
		}
		if latest.status == statusDeleted {
			return fmt.Errorf("list %s is deleted: %w", in.ListFedID, federation.ErrListGone)
		}
		members, removed := 0, 0
		for _, address := range in.Recipients {
			if contains(latest.members, address) {
				members++
				continue
			}
			was, err := wasMember(ctx, tx, l.id, address)
			if err != nil {
				return err
			}
			if was {
				removed++
			}
		}
		if members == 0 {
			if removed == len(in.Recipients) {
				return fmt.Errorf("every recipient was removed from list %s: %w", in.ListFedID, federation.ErrListGone)
			}
			return fmt.Errorf("no recipient is a member of list %s yet: %w", in.ListFedID, federation.ErrNotMember)
		}
		if !in.History && !contains(latest.members, in.Task.ChangedBy) {
			if in.ListRevision > latest.number {
				return fmt.Errorf("%s is not a member in revision %d of %s: %w", in.Task.ChangedBy, latest.number,
					in.ListFedID, federation.ErrNotMember)
			}
			return nil
		}
		return s.storeTask(ctx, tx, l, in.Task)
	})
}

// storeTask stores a received revision once, creating the task if it is
// new here, and records the change for everyone here who holds the list.
func (s *Service) storeTask(ctx context.Context, tx *sql.Tx, l *listRow, w federation.Task) error {
	held, err := store.SelectInt(ctx, tx,
		`SELECT COUNT(*) FROM "g_task_revision" WHERE "revision_id" = ?`, strings.ToLower(w.RevisionID))
	if err != nil {
		return fmt.Errorf("look up task revision: %w", err)
	}
	if held > 0 {
		return nil
	}
	createdAt, err := federation.ParseTimestamp(w.CreatedAt)
	if err != nil {
		return err
	}
	gTaskID, err := store.SelectInt(ctx, tx, `SELECT "id" FROM "g_task" WHERE "federation_id" = ? LIMIT 1`, w.FederationID)
	if err != nil {
		return fmt.Errorf("look up task: %w", err)
	}
	if gTaskID == 0 {
		if gTaskID, err = store.Insert(ctx, tx,
			`INSERT INTO "g_task" ("federation_id", "g_task_list_id", "created_by", "created_at") VALUES (?,?,?,?)`,
			w.FederationID, l.id, strings.ToLower(w.CreatedBy), createdAt); err != nil {
			return fmt.Errorf("create task: %w", err)
		}
	} else {
		listID, err := store.SelectInt(ctx, tx, `SELECT "g_task_list_id" FROM "g_task" WHERE "id" = ?`, gTaskID)
		if err != nil {
			return fmt.Errorf("look up task: %w", err)
		}
		if listID != l.id {
			return fmt.Errorf("task %s is in another list: %w", w.FederationID, federation.ErrBadTask)
		}
	}
	changedAt := w.ChangedAt
	now := s.db.Clock().UTC()
	if at, err := federation.ParseTimestamp(changedAt); err == nil && at.After(now.Add(aheadLimit)) {
		changedAt = federation.FormatTimestamp(now)
	}
	r := &revision{
		gTaskID:    gTaskID,
		revisionID: w.RevisionID,
		status:     w.Status,
		title:      w.Title,
		note:       w.Note,
		important:  w.Important,
		done:       w.Done,
		due:        w.Due,
		repeat:     w.Repeat,
		steps:      w.Steps,
		categories: w.Categories,
		assignee:   strings.ToLower(w.Assignee),
		position:   w.Position,
		changedAt:  changedAt,
		changedBy:  strings.ToLower(w.ChangedBy),
	}
	if w.DoneAt != "" {
		if at, err := federation.ParseTimestamp(w.DoneAt); err == nil {
			r.doneAt = sql.NullTime{Time: at, Valid: true}
		}
	}
	if err := s.writeRevision(ctx, tx, r); err != nil {
		return err
	}
	return s.touchTask(ctx, tx, l.id, gTaskID)
}

// ReceiveTaskLeave removes a member who left a list owned here, by a
// revision that removes them as if the owner had (RFC 16.5). A leave for a
// list not held or not owned here, or from someone who is not a member,
// changes nothing.
func (s *Service) ReceiveTaskLeave(ctx context.Context, in federation.TaskLeaveInbound) error {
	return s.db.Tx(ctx, func(tx *sql.Tx) error {
		l, err := listByFedID(ctx, tx, in.ListFedID)
		if err != nil || l == nil {
			return err
		}
		if !strings.EqualFold(l.owner, in.OwnerEmail) || s.remote(l.owner) {
			return nil
		}
		latest, err := latestRevision(ctx, tx, l.id)
		if err != nil || latest == nil {
			return err
		}
		if latest.status != statusActive || !contains(latest.members, in.MemberEmail) ||
			strings.EqualFold(in.MemberEmail, l.owner) {
			return nil
		}
		next := *latest
		next.members = without(latest.members, []string{in.MemberEmail})
		return s.revise(ctx, tx, l, latest, &next, []string{in.MemberEmail}, nil)
	})
}

// TaskListUndelivered hears from the outbox that a list revision did not
// reach some members. Those whose Domain refused them as unknown, or does
// not do tasks, are dropped by a new revision, so the other Domains stop
// listing them, and are not named as removed, since they never had the list
// (RFC 16.1, 16.5). The owner is told in their inbox in every case, under
// "Sharing failed: {name}".
func (s *Service) TaskListUndelivered(ctx context.Context, b federation.TaskListBounce) error {
	if b.GTaskListID == 0 || len(b.Recipients) == 0 {
		return nil
	}
	l, err := loadList(ctx, s.db, b.GTaskListID)
	if err != nil || l == nil || s.remote(l.owner) {
		return err
	}
	name := b.Name
	if b.Refused || b.Unreachable {
		err := s.db.Tx(ctx, func(tx *sql.Tx) error {
			latest, err := latestRevision(ctx, tx, l.id)
			if err != nil || latest == nil || latest.status != statusActive {
				return err
			}
			name = latest.name
			gone := without(latest.members, without(latest.members, b.Recipients))
			if len(gone) == 0 {
				return nil
			}
			next := *latest
			next.members = without(latest.members, gone)
			return s.revise(ctx, tx, l, latest, &next, nil, nil)
		})
		if err != nil {
			return err
		}
	}
	who := strings.Join(b.Recipients, ", ")
	var body string
	switch {
	case b.Refused:
		body = fmt.Sprintf("\"%s\" could not be shared with them: %s does not know them. "+
			"They are no longer members.\n", name, b.PeerDomain)
	case b.Unreachable:
		body = fmt.Sprintf("\"%s\" cannot be shared with them: %s does not take lists from other Domains. "+
			"They are no longer members.\n", name, b.PeerDomain)
	case b.Backfill:
		body = fmt.Sprintf("\"%s\" has not reached them yet: %s did not answer. "+
			"It will be sent again when %s can be reached.\n", name, b.PeerDomain, b.PeerDomain)
	default:
		body = fmt.Sprintf("\"%s\" could not be delivered.\n", name)
	}
	// The same lines a bounce of a message has (RFC 6.5).
	reason := b.ErrorCode
	if b.HTTPStatus != 0 {
		reason = fmt.Sprintf("%s (HTTP %d)", b.ErrorCode, b.HTTPStatus)
	}
	body += fmt.Sprintf("\nRecipients: %s\nDestination domain: %s\nReason: %s\n", who, b.PeerDomain, reason)
	s.notice(ctx, l.owner, name, body)
	return nil
}
