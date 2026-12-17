package task

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/103mail/webmail-server/internal/federation"
)

// Federator is what the tasks domain needs of the federation service to
// reach members on other Domains (RFC 16). The types are the federation
// package's, which owns the wire, so the dependency runs one way.
type Federator interface {
	// IsLocal reports whether a DNS domain is one this Server hosts.
	IsLocal(domain string) bool
	// OriginFor returns the local Domain an address sends as.
	OriginFor(address string) (*federation.LocalDomain, bool)
	// Tasks reports whether a Domain implements the tasks extension.
	Tasks(ctx context.Context, domain string) (bool, error)
	// EnqueueTaskList, EnqueueTask and EnqueueTaskLeave write an envelope
	// to the outbox in the caller's transaction.
	EnqueueTaskList(ctx context.Context, tx *sql.Tx, out federation.TaskListOutbound) error
	EnqueueTask(ctx context.Context, tx *sql.Tx, out federation.TaskOutbound) error
	EnqueueTaskLeave(ctx context.Context, tx *sql.Tx, out federation.TaskLeaveOutbound) error
}

// Federate lets lists reach members on other Domains. Without it every list
// stays on this Server.
func (s *Service) Federate(f Federator) { s.fed = f }

// remote reports whether an address lives on another Domain.
func (s *Service) remote(address string) bool {
	return s.fed != nil && !s.fed.IsLocal(federation.DomainOf(address))
}

// remoteByDomain groups the addresses that live elsewhere by their Domain,
// which is who each envelope goes to.
func (s *Service) remoteByDomain(addresses []string) map[string][]string {
	out := map[string][]string{}
	for _, a := range addresses {
		if s.remote(a) && !federation.IsMailerDaemon(a) {
			domain := federation.DomainOf(a)
			if !contains(out[domain], a) {
				out[domain] = append(out[domain], a)
			}
		}
	}
	return out
}

// discoveryTimeout bounds how long sharing waits on a Domain's descriptor.
// It is ours, not the RFC's.
const discoveryTimeout = 5 * time.Second

// reachable splits addresses into those a list can reach and those it
// cannot: addresses on a Domain that does not advertise tasks, addresses on
// no Webmail Domain at all, which only email could reach (RFC 16.1, 16.8),
// and addresses on this Server that nobody has. It is called before the
// transaction, because it may wait on the network.
func (s *Service) reachable(ctx context.Context, addresses []string) ([]string, []string) {
	known := map[string]bool{}
	var ok, unreachable []string
	for _, a := range addresses {
		if !s.remote(a) {
			if has, err := hasAccount(ctx, s.db, a); err == nil && has {
				ok = append(ok, a)
			} else {
				unreachable = append(unreachable, a)
			}
			continue
		}
		domain := federation.DomainOf(a)
		tasks, seen := known[domain]
		if !seen {
			check, cancel := context.WithTimeout(ctx, discoveryTimeout)
			has, err := s.fed.Tasks(check, domain)
			cancel()
			tasks = err == nil && has
			known[domain] = tasks
		}
		if tasks {
			ok = append(ok, a)
		} else {
			unreachable = append(unreachable, a)
		}
	}
	return ok, unreachable
}

// toWireList is a revision as the task_list object of its envelope.
func toWireList(l *listRow, r *listRevision, removed []string) federation.TaskList {
	return federation.TaskList{
		FederationID: l.fedID,
		Revision:     r.number,
		ChangedAt:    federation.FormatTimestamp(r.changedAt),
		Status:       r.status,
		Owner:        federation.Organizer{Email: l.owner, Name: l.ownerName},
		Name:         r.name,
		Members:      r.members,
		Removed:      removed,
	}
}

// toWireTask is a revision as the task object of its envelope.
func toWireTask(t taskRow, r *revision) federation.Task {
	out := federation.Task{
		FederationID: t.fedID,
		RevisionID:   r.revisionID,
		ChangedAt:    r.changedAt,
		ChangedBy:    r.changedBy,
		CreatedAt:    federation.FormatTimestamp(t.createdAt),
		CreatedBy:    t.createdBy,
		Status:       r.status,
		Title:        r.title,
		Note:         r.note,
		Important:    r.important,
		Done:         r.done,
		Due:          r.due,
		Repeat:       r.repeat,
		Steps:        r.steps,
		Categories:   r.categories,
		Assignee:     r.assignee,
		Position:     r.position,
	}
	if r.done && r.doneAt.Valid {
		out.DoneAt = federation.FormatTimestamp(r.doneAt.Time)
	}
	if out.Steps == nil {
		out.Steps = []federation.TaskStep{}
	}
	return out
}

// publishList queues a revision written here for the Domain of every member
// and of everyone it removes, each Domain with only its own addresses as
// recipients, in envelopes of at most 100 (RFC 16.2). A list whose only
// member is its owner is never sent anywhere (RFC 16.7). The Domains of the
// members it adds then get the list's tasks (RFC 16.6).
func (s *Service) publishList(ctx context.Context, tx *sql.Tx, l *listRow, r *listRevision, removed, added []string) error {
	if s.fed == nil {
		return nil
	}
	byDomain := s.remoteByDomain(append(append([]string{}, r.members...), removed...))
	if len(byDomain) == 0 {
		return nil
	}
	origin, ok := s.fed.OriginFor(l.owner)
	if !ok {
		return fmt.Errorf("cannot share a list owned by %s: it is not on a Domain hosted here", l.owner)
	}
	wire := toWireList(l, r, removed)
	for _, domain := range sortedKeys(byDomain) {
		for _, chunk := range chunks(byDomain[domain], 100) {
			if err := s.fed.EnqueueTaskList(ctx, tx, federation.TaskListOutbound{
				PeerDomain:   domain,
				OriginDomain: origin.Domain,
				TaskList:     wire,
				Recipients:   chunk,
				RelatedID:    l.id,
			}); err != nil {
				return err
			}
		}
	}
	if r.status != statusActive {
		return nil
	}
	return s.sendHistory(ctx, tx, l, r, origin.Domain, added)
}

// sendHistory sends the members just added on other Domains the winning
// revision of every task of the list that is not deleted, completed ones
// included, addressed to them alone. Only the owner's Domain sends it (RFC
// 16.6).
func (s *Service) sendHistory(ctx context.Context, tx *sql.Tx, l *listRow, r *listRevision, origin string,
	added []string) error {
	byDomain := s.remoteByDomain(added)
	if len(byDomain) == 0 {
		return nil
	}
	states, err := statesWhere(ctx, tx, `"g_task"."g_task_list_id" = ?`, l.id)
	if err != nil {
		return err
	}
	for _, st := range states {
		if st.deleted {
			continue
		}
		wire := toWireTask(st.task, st.win)
		for _, domain := range sortedKeys(byDomain) {
			for _, chunk := range chunks(byDomain[domain], 100) {
				if err := s.fed.EnqueueTask(ctx, tx, federation.TaskOutbound{
					PeerDomain:   domain,
					OriginDomain: origin,
					ListFedID:    l.fedID,
					OwnerEmail:   l.owner,
					ListRevision: r.number,
					Task:         wire,
					History:      true,
					Recipients:   chunk,
					RelatedID:    st.task.id,
				}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// publishTask queues a task revision a member made here for every other
// Domain that has a member, listing all of that Domain's members (RFC 16.6).
func (s *Service) publishTask(ctx context.Context, tx *sql.Tx, l *listRow, latest *listRevision, t taskRow,
	r *revision) error {
	if s.fed == nil {
		return nil
	}
	byDomain := s.remoteByDomain(latest.members)
	if len(byDomain) == 0 {
		return nil
	}
	origin, ok := s.fed.OriginFor(r.changedBy)
	if !ok {
		return fmt.Errorf("cannot send a task changed by %s: it is not on a Domain hosted here", r.changedBy)
	}
	wire := toWireTask(t, r)
	for _, domain := range sortedKeys(byDomain) {
		for _, chunk := range chunks(byDomain[domain], 100) {
			if err := s.fed.EnqueueTask(ctx, tx, federation.TaskOutbound{
				PeerDomain:   domain,
				OriginDomain: origin.Domain,
				ListFedID:    l.fedID,
				OwnerEmail:   l.owner,
				ListRevision: latest.number,
				Task:         wire,
				Recipients:   chunk,
				RelatedID:    t.id,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// tellUnreachable writes the owner the mailer-daemon message RFC 16.1 asks
// for: the list, and who it cannot reach. It names nothing else of the list,
// and never leaves this Server.
func (s *Service) tellUnreachable(ctx context.Context, owner, name string, addresses []string) {
	if len(addresses) == 0 {
		return
	}
	who := strings.Join(addresses, ", ")
	s.notice(ctx, owner, name, fmt.Sprintf(
		"These addresses could not be added to \"%s\": %s.\n\n"+
			"Their Domain does not take lists from other Domains, they are not on a Webmail Domain, "+
			"or nobody has the address. Nothing about the list was sent to them.\n\nRecipients: %s\nReason: unreachable\n",
		name, who, who))
}

func (s *Service) notice(ctx context.Context, owner, name, body string) {
	if s.notices == nil {
		return
	}
	// A notice that cannot be written is not worth failing the change for:
	// the list is stored either way.
	_ = s.notices.Notice(ctx, federation.DomainOf(owner), owner, "Sharing failed: "+name, body)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func chunks(list []string, size int) [][]string {
	var out [][]string
	for len(list) > size {
		out = append(out, list[:size])
		list = list[size:]
	}
	if len(list) > 0 {
		out = append(out, list)
	}
	return out
}
