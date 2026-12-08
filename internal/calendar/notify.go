package calendar

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/103mail/webmail-server/internal/federation"
)

// The changes an attendee is told of as they happen (RFC 15.3). Any other
// revision, a new title or document say, only makes the meeting unseen in the
// listing until they answer it.
const (
	ChangeInvited   = "invited"
	ChangeMoved     = "moved"
	ChangeCancelled = "cancelled"
)

// Notice tells one customer that a meeting they have changed in a way worth
// interrupting them for. It is in-app only (ADR 7): it names their own copy
// of the meeting, which they can read with everything else it holds.
type Notice struct {
	CustomerID int64
	// MeetingID and CalendarID are the customer's own ids for the meeting
	// and the calendar it is in.
	MeetingID  int64
	CalendarID int64
	// Change is ChangeInvited, ChangeMoved or ChangeCancelled.
	Change   string
	Revision int
	Title    string
}

// OnNotice sets what is told of each Notice, once the revision behind it is
// stored. Unset, nobody is told, and the listing's unseen is all there is.
func (s *Service) OnNotice(fn func(ctx context.Context, n Notice)) { s.onNotice = fn }

// announce tells the attendees here of what changed for them from revision
// before, 0 for none, to the latest revision of a meeting. It runs after the
// change is committed, so that nobody is told of one that did not happen, and
// it reads both revisions afresh, so that whoever changed the meeting, here
// or on the organizer's Domain, the rules are the same. A revision that is
// not the highest held changes nothing shown, so it tells nobody.
//
// The organizer, who made the change, is not told. Someone the latest
// revision removes is told it is cancelled for them, and someone it invites
// that they are invited, whatever else it changes.
func (s *Service) announce(ctx context.Context, gMeetingID int64, before int) {
	if s.onNotice == nil {
		return
	}
	notices, err := s.changesFor(ctx, gMeetingID, before)
	if err != nil {
		// Not worth failing over: the change is stored, and the listing
		// shows it as unseen.
		return
	}
	for _, n := range notices {
		s.onNotice(ctx, n)
	}
}

func (s *Service) changesFor(ctx context.Context, gMeetingID int64, before int) ([]Notice, error) {
	m, err := loadMeeting(ctx, s.db, gMeetingID)
	if err != nil || m == nil {
		return nil, err
	}
	latest, err := latestRevision(ctx, s.db, gMeetingID)
	if err != nil || latest == nil || latest.number <= before {
		return nil, err
	}
	attendees, err := attendeesOf(ctx, s.db, latest.id)
	if err != nil {
		return nil, err
	}
	var prev *revision
	var prevAttendees []string
	if before > 0 {
		prev, err = scanRevision(s.db.QueryRowContext(ctx,
			`SELECT `+revisionColumns+` FROM "g_meeting_revision" WHERE "g_meeting_id" = ? AND "revision" = ? LIMIT 1`,
			gMeetingID, before))
		if err != nil {
			return nil, fmt.Errorf("look up the revision before: %w", err)
		}
		if prevAttendees, err = attendeesOf(ctx, s.db, prev.id); err != nil {
			return nil, err
		}
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT "id", "customer_id", "mailbox_id" FROM "meeting" WHERE "g_meeting_id" = ? AND "deleted_at" IS NULL `+
			`ORDER BY "id"`, gMeetingID)
	if err != nil {
		return nil, fmt.Errorf("list meeting projections: %w", err)
	}
	var notices []Notice
	for rows.Next() {
		var n Notice
		if err := rows.Scan(&n.MeetingID, &n.CustomerID, &n.CalendarID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan meeting projection: %w", err)
		}
		notices = append(notices, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list meeting projections: %w", err)
	}

	var out []Notice
	for _, n := range notices {
		aliases, err := aliasesOf(ctx, s.db, n.CalendarID)
		if err != nil {
			return nil, err
		}
		if contains(aliases, m.organizer) {
			continue
		}
		was, is := anyOf(prevAttendees, aliases), anyOf(attendees, aliases)
		switch {
		case is && !was:
			n.Change = ChangeInvited
		case was && !is:
			n.Change = ChangeCancelled
		case is && was:
			n.Change = changeOf(prev, latest)
		}
		if n.Change == "" {
			continue
		}
		n.Revision, n.Title = latest.number, latest.title
		out = append(out, n)
	}
	return out, nil
}

// changeOf is what a revision changes that is worth telling an attendee:
// the meeting, or one of its occurrences, cancelled, or its time changed.
// Cancelling outweighs moving, since a cancelled meeting has no time to keep.
func changeOf(prev, next *revision) string {
	if next.status == federation.StatusCancelled {
		if prev.status != federation.StatusCancelled {
			return ChangeCancelled
		}
		return ""
	}
	cancelled := func(r *revision) map[string]bool {
		out := map[string]bool{}
		for _, ov := range r.overrides {
			if ov.Status == federation.StatusCancelled {
				out[ov.Occurrence] = true
			}
		}
		return out
	}
	before := cancelled(prev)
	for occurrence := range cancelled(next) {
		if !before[occurrence] {
			return ChangeCancelled
		}
	}
	if timing(prev) != timing(next) {
		return ChangeMoved
	}
	return ""
}

// timing renders everything that decides when a meeting's occurrences are:
// its first occurrence, zone, rule, and each occurrence moved on its own.
func timing(r *revision) string {
	type moved struct{ Occurrence, Start, End string }
	var overrides []moved
	for _, ov := range r.overrides {
		if ov.Start != "" || ov.End != "" {
			overrides = append(overrides, moved{ov.Occurrence, ov.Start, ov.End})
		}
	}
	raw, _ := json.Marshal(struct {
		Start, End string
		Zone       string
		AllDay     bool
		Repeat     any
		Overrides  []moved
	}{r.start.UTC().Format(time.RFC3339), r.end.UTC().Format(time.RFC3339), r.timeZone, r.allDay, r.repeat, overrides})
	return string(raw)
}

func anyOf(list, addresses []string) bool {
	for _, a := range addresses {
		if contains(list, a) {
			return true
		}
	}
	return false
}
