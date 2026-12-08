package calendar

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/103mail/webmail-server/internal/federation"
)

// told records the notices a Service gives, as "address change revision".
type told struct {
	f   *fixture
	got []string
	who map[int64]string
}

func tellTo(f *fixture, attendees ...attendee) *told {
	t := &told{f: f, who: map[int64]string{}}
	for _, a := range attendees {
		t.who[a.customerID] = a.email
	}
	f.svc.OnNotice(func(ctx context.Context, n Notice) {
		t.got = append(t.got, fmt.Sprintf("%s %s %d", t.who[n.CustomerID], n.Change, n.Revision))
	})
	return t
}

// expect checks what was told since the last check.
func (t *told) expect(step string, want ...string) {
	t.f.t.Helper()
	if strings.Join(t.got, "; ") != strings.Join(want, "; ") {
		t.f.t.Errorf("%s: told %q, want %q", step, t.got, want)
	}
	t.got = nil
}

// Given a meeting organized here, when the organizer invites, moves, renames,
// cancels an occurrence, removes someone or cancels the meeting, then each
// attendee here is told of an invitation, a change of time and a cancellation
// that concerns them, and of nothing else, and the organizer of nothing
// (RFC 15.3).
func TestAttendeesAreToldOfInvitationsMovesAndCancellations(t *testing.T) {
	f := newFixture(t, false)
	ctx := context.Background()
	alice := newAttendee(t, f.db, "alice@example.test", "Alice")
	bob := newAttendee(t, f.db, "bob@example.test", "Bob")
	carol := newAttendee(t, f.db, "carol@example.test", "Carol")
	told := tellTo(f, alice, bob, carol)

	meeting, err := f.svc.AddMeeting(ctx, alice.customerID, alice.mailboxID, NewMeeting{
		Attendees: []string{"bob@example.test"}, Title: "Launch review",
		StartTime: launch, EndTime: launch.Add(time.Hour), TimeZone: "UTC", RepeatRule: "FREQ=WEEKLY;COUNT=3",
	})
	if err != nil {
		t.Fatal(err)
	}
	told.expect("creating", "bob@example.test invited 1")

	change := func(step string, ch Change) {
		t.Helper()
		if ok, err := f.svc.UpdateMeeting(ctx, alice.customerID, meeting, ch); err != nil || !ok {
			t.Fatalf("%s: UpdateMeeting = %v, %v", step, ok, err)
		}
	}
	change("renaming", Change{Title: ptr("Launch")})
	told.expect("renaming")

	later := launch.Add(2 * time.Hour)
	change("moving", Change{StartTime: &later})
	told.expect("moving", "bob@example.test moved 3")

	if ok, err := f.svc.AddAttendee(ctx, alice.customerID, meeting, "carol@example.test"); err != nil || !ok {
		t.Fatalf("AddAttendee = %v, %v", ok, err)
	}
	told.expect("inviting Carol", "carol@example.test invited 4")

	second := later.AddDate(0, 0, 7)
	moved := second.Add(time.Hour)
	change("moving one occurrence", Change{Occurrence: rfc3339(second), StartTime: &moved})
	told.expect("moving one occurrence", "bob@example.test moved 5", "carol@example.test moved 5")

	change("cancelling one occurrence", Change{Occurrence: rfc3339(second), Status: ptr("cancelled")})
	told.expect("cancelling one occurrence", "bob@example.test cancelled 6", "carol@example.test cancelled 6")

	if ok, err := f.svc.RemoveAttendee(ctx, alice.customerID, meeting, "carol@example.test"); err != nil || !ok {
		t.Fatalf("RemoveAttendee = %v, %v", ok, err)
	}
	told.expect("removing Carol", "carol@example.test cancelled 7")

	change("cancelling", Change{Status: ptr("cancelled")})
	told.expect("cancelling", "bob@example.test cancelled 8")
	change("renaming a cancelled meeting", Change{Title: ptr("Off")})
	told.expect("renaming a cancelled meeting")
}

// Given a meeting from another Domain, when its revisions arrive in any
// order, then the attendee here is told of what the highest one changes, and
// a late or repeated revision tells nobody anything.
func TestAttendeesAreToldOfReceivedRevisions(t *testing.T) {
	f := newFixture(t, true)
	ctx := context.Background()
	bob := newAttendee(t, f.db, "bob@example.test", "Bob")
	told := tellTo(f, bob)

	deliver := func(m federation.Meeting) {
		t.Helper()
		if _, _, err := f.svc.DeliverMeeting(ctx, federation.MeetingInbound{OriginDomain: "peer.test", Meeting: m,
			Recipients: []string{"bob@example.test"}}); err != nil {
			t.Fatal(err)
		}
	}
	deliver(wireMeeting(2, "Second", "bob@example.test"))
	told.expect("the first revision to arrive", "bob@example.test invited 2")
	deliver(wireMeeting(1, "First", "bob@example.test"))
	told.expect("an earlier revision arriving late")

	moved := wireMeeting(3, "Third", "bob@example.test")
	moved.Start, moved.End = "2026-11-03T10:00:00.000Z", "2026-11-03T11:00:00.000Z"
	deliver(moved)
	told.expect("a move", "bob@example.test moved 3")
	deliver(moved)
	told.expect("the same revision again")

	out := wireMeeting(4, "Fourth")
	out.Start, out.End = moved.Start, moved.End
	deliver(out)
	told.expect("a revision without Bob", "bob@example.test cancelled 4")
}
