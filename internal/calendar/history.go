package calendar

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/103mail/webmail-server/internal/store"
)

// History is a meeting as the history of one attendee on this Domain: the
// revisions held from the one that invited them, and every answer held. It
// carries no title or description, since it is only read by the controls of
// the end-to-end suite (ADR 20).
type History struct {
	FederationID string `json:"federationId"`
	Organizer    string `json:"organizer"`
	// MeetingIDs are the attendee's own ids for the meeting, as the
	// calendar API names it.
	MeetingIDs []int64           `json:"meetingIds"`
	Revisions  []HistoryRevision `json:"revisions"`
	Answers    []HistoryAnswer   `json:"answers"`
}

// HistoryRevision is one revision held, in UTC.
type HistoryRevision struct {
	Revision  int      `json:"revision"`
	Status    string   `json:"status"`
	Start     string   `json:"start"`
	End       string   `json:"end"`
	TimeZone  string   `json:"timeZone"`
	Attendees []string `json:"attendees"`
}

// HistoryAnswer is one answer held, oldest first.
type HistoryAnswer struct {
	Email      string `json:"email"`
	Answer     string `json:"answer"`
	Revision   int    `json:"revision"`
	Occurrence string `json:"occurrence,omitempty"`
	AnsweredAt string `json:"answeredAt"`
}

// HistoryOf lists the meetings an address was ever invited to on this
// Domain. Its history starts at the first revision that lists it, since a
// Domain that invites someone later is sent the current revision only (RFC
// 15.3), and for someone removed it ends at the revision they are shown,
// since they are sent nothing later (RFC 15.4).
func (s *Service) HistoryOf(ctx context.Context, member string) ([]History, error) {
	member = store.Address(member)
	meetingIDs, err := store.SelectInts(ctx, s.db,
		`SELECT DISTINCT "g_meeting_revision"."g_meeting_id" FROM "g_meeting_revision" `+
			`JOIN "g_meeting_attendee" ON "g_meeting_attendee"."g_meeting_revision_id" = "g_meeting_revision"."id" `+
			`WHERE "g_meeting_attendee"."email" = ? ORDER BY "g_meeting_revision"."g_meeting_id"`, member)
	if err != nil {
		return nil, fmt.Errorf("list meetings of %s: %w", member, err)
	}
	out := []History{}
	for _, gMeetingID := range meetingIDs {
		h, err := s.historyOf(ctx, gMeetingID, member)
		if err != nil {
			return nil, err
		}
		if h != nil {
			out = append(out, *h)
		}
	}
	return out, nil
}

func (s *Service) historyOf(ctx context.Context, gMeetingID int64, member string) (*History, error) {
	v, err := s.viewOf(ctx, s.db, gMeetingID, []string{member})
	if err != nil || v == nil {
		return nil, err
	}
	first, err := store.SelectInt(ctx, s.db,
		`SELECT COALESCE(MIN("g_meeting_revision"."revision"), 0) FROM "g_meeting_revision" `+
			`JOIN "g_meeting_attendee" ON "g_meeting_attendee"."g_meeting_revision_id" = "g_meeting_revision"."id" `+
			`WHERE "g_meeting_revision"."g_meeting_id" = ? AND "g_meeting_attendee"."email" = ?`, gMeetingID, member)
	if err != nil {
		return nil, fmt.Errorf("look up the invitation: %w", err)
	}
	h := &History{FederationID: v.meeting.fedID, Organizer: v.meeting.organizer,
		Revisions: []HistoryRevision{}, Answers: []HistoryAnswer{}}
	if h.MeetingIDs, err = store.SelectInts(ctx, s.db,
		`SELECT "meeting"."id" FROM "meeting" JOIN "alias" ON "alias"."mailbox_id" = "meeting"."mailbox_id" `+
			`WHERE "meeting"."g_meeting_id" = ? AND "alias"."email" = ? ORDER BY "meeting"."id"`, gMeetingID, member); err != nil {
		return nil, fmt.Errorf("look up meeting projection: %w", err)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT `+revisionColumns+` FROM "g_meeting_revision" WHERE "g_meeting_id" = ? AND "revision" >= ? `+
			`AND "revision" <= ? ORDER BY "revision"`, gMeetingID, first, v.revision.number)
	if err != nil {
		return nil, fmt.Errorf("list meeting revisions: %w", err)
	}
	var revisions []*revision
	for rows.Next() {
		r, err := scanRevision(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan meeting revision: %w", err)
		}
		revisions = append(revisions, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list meeting revisions: %w", err)
	}
	for _, r := range revisions {
		attendees, err := attendeesOf(ctx, s.db, r.id)
		if err != nil {
			return nil, err
		}
		h.Revisions = append(h.Revisions, HistoryRevision{Revision: r.number, Status: r.status,
			Start: rfc3339(r.start), End: rfc3339(r.end), TimeZone: r.timeZone, Attendees: attendees})
	}

	answers, err := s.db.QueryContext(ctx,
		`SELECT "email", "will_attend", "revision", "occurrence", "answered_at" FROM "g_meeting_rsvp" `+
			`WHERE "g_meeting_id" = ? ORDER BY "answered_at", "id"`, gMeetingID)
	if err != nil {
		return nil, fmt.Errorf("list answers: %w", err)
	}
	defer answers.Close()
	for answers.Next() {
		var a HistoryAnswer
		var occurrence sql.NullString
		var at time.Time
		if err := answers.Scan(&a.Email, &a.Answer, &a.Revision, &occurrence, &at); err != nil {
			return nil, fmt.Errorf("scan answer: %w", err)
		}
		a.Email, a.Occurrence, a.AnsweredAt = strings.ToLower(a.Email), occurrence.String, rfc3339(at)
		h.Answers = append(h.Answers, a)
	}
	return h, answers.Err()
}
