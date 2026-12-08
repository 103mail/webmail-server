package wsbridge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/103mail/webmail-server/internal/blob"
	"github.com/103mail/webmail-server/internal/calendar"
	"github.com/103mail/webmail-server/internal/chat"
	"github.com/103mail/webmail-server/internal/store"
	"github.com/103mail/webmail-server/internal/store/storetest"
)

// Given a user with two connections open and one not yet connected, when one
// of their meetings is moved, then each open connection gets a meeting frame
// naming their own copy of it, and nobody else's connection gets anything.
func TestPushMeeting(t *testing.T) {
	ctx := context.Background()
	db := storetest.Open(t)
	chats := chat.New(db, blob.New(t.TempDir()))

	var mu sync.Mutex
	pushed := map[string]Frame{}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var f Frame
		if err := json.Unmarshal(body, &f); err != nil {
			t.Errorf("pushed %q: %v", body, err)
		}
		mu.Lock()
		pushed[strings.TrimPrefix(r.URL.Path, "/")] = f
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	defer proxy.Close()
	t.Setenv("WEBMAIL_WS_PUSH_URL", proxy.URL)
	bridge := New(chats, nil)

	customer := func(name string) int64 {
		id, err := store.Insert(ctx, db, `INSERT INTO "customer" ("name") VALUES (?)`, name)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	session := func(customerID int64, connect bool) string {
		s, err := chats.NewSession(ctx, customerID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if connect {
			if _, err := chats.ClaimSession(ctx, s.ClientID); err != nil {
				t.Fatal(err)
			}
		}
		return s.ClientID
	}
	bob, carol := customer("Bob"), customer("Carol")
	phone, laptop := session(bob, true), session(bob, true)
	session(bob, false)
	session(carol, true)

	bridge.PushMeeting(ctx, calendar.Notice{CustomerID: bob, MeetingID: 12, CalendarID: 3,
		Change: calendar.ChangeMoved, Revision: 4, Title: "Launch review"})

	if len(pushed) != 2 {
		t.Fatalf("pushed to %d connections, want Bob's two open ones: %+v", len(pushed), pushed)
	}
	for _, clientID := range []string{phone, laptop} {
		f := pushed[clientID]
		if f.Type != TypeMeeting || f.MeetingID != "12" || f.CalendarID != "3" || f.Change != "moved" ||
			f.Revision != 4 || f.Title != "Launch review" {
			t.Errorf("pushed to %s: %+v", clientID, f)
		}
	}
}
