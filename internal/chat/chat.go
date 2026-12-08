// Package chat implements the chat domain: chats, participants, messages,
// attachments, presence and typing indicators.
//
// Presence and typing are implemented against the presence_status,
// typing_indicator and message_status tables. The PHP ChatClient returns
// hard-coded placeholders for those three, which is why the OpenAPI marks them
// "501 Not yet implemented"; the tables exist, so this package uses them.
package chat

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/103mail/webmail-server/internal/blob"
	"github.com/103mail/webmail-server/internal/federation"
	"github.com/103mail/webmail-server/internal/store"
)

// EditWindow is how long after sending a message may still be edited or
// deleted by its author.
const EditWindow = 15 * time.Minute

// TypingTTL is how long a typing indicator stays visible without a keystroke.
const TypingTTL = 3 * time.Second

// Service implements the chat domain.
type Service struct {
	db   *store.DB
	blob *blob.Store
	// fed is nil when no Domain federates, and every chat stays on this
	// Server, as it did before chat crossed Domains (RFC 14).
	fed Federator
	// received, when set, is told of each new message from another Domain,
	// so the open connections of its recipients see it at once.
	received func(ctx context.Context, gChatID, gMessageID int64)
}

// OnReceived sets what is told of each new message from another Domain once
// it is stored. The WebSocket bridge pushes it on.
func (s *Service) OnReceived(fn func(ctx context.Context, gChatID, gMessageID int64)) {
	s.received = fn
}

// MessageByCanonical returns one message of a chat as the customer sees it,
// by its canonical id, or nil if they have no copy of it.
func (s *Service) MessageByCanonical(ctx context.Context, customerID, chatID, gMessageID int64) (*Message, error) {
	messages, err := s.ListMessages(ctx, customerID, chatID, "")
	if err != nil {
		return nil, err
	}
	for i := range messages {
		if messages[i].gID == gMessageID {
			return &messages[i], nil
		}
	}
	return nil, nil
}

// New returns a Service. attachments is the directory holding attachment bytes.
func New(db *store.DB, attachments *blob.Store) *Service {
	return &Service{db: db, blob: attachments}
}

// ParticipantRef is a chat member as listed on a chat.
type ParticipantRef struct {
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
}

// Chat is a conversation as one customer sees it.
type Chat struct {
	ChatID                 int64            `json:"chatId"`
	Type                   string           `json:"type"`
	Name                   *string          `json:"name"`
	UnreadCount            int64            `json:"unreadCount"`
	Muted                  bool             `json:"muted"`
	NotificationPreference string           `json:"notificationPreference"`
	Participants           []ParticipantRef `json:"participants"`
	CreatedAt              string           `json:"createdAt"`
	// LastMessageAt is when the newest message in the chat was sent, or empty
	// for a chat with none. A chat list sorts by recent activity, and creation
	// time is not that: a long-running conversation would sink below one nobody
	// has spoken in since it was opened.
	LastMessageAt string `json:"lastMessageAt"`
	// LastMessage previews the newest message this customer received, or is
	// nil for a chat with none.
	LastMessage *MessagePreview `json:"lastMessage"`
}

// MessagePreview is the newest message of a chat, as a chat list shows it.
type MessagePreview struct {
	SenderEmail     string `json:"senderEmail"`
	SenderName      string `json:"senderName"`
	Body            string `json:"body"`
	CreatedAt       string `json:"createdAt"`
	AttachmentCount int64  `json:"attachmentCount"`
	// DeliveryStatus is what a chat list shows as ticks on your own message.
	DeliveryStatus *DeliveryStatus `json:"deliveryStatus"`
}

// Participant is a chat member with presence and membership dates.
type Participant struct {
	ParticipantID int64   `json:"participantId"`
	Email         string  `json:"email"`
	Name          string  `json:"name"`
	Role          string  `json:"role"`
	Status        string  `json:"status"`
	JoinedAt      string  `json:"joinedAt"`
	LeftAt        *string `json:"leftAt"`
}

// AttachmentRef is chat attachment metadata.
type AttachmentRef struct {
	AttachmentID int64  `json:"attachmentId"`
	FileName     string `json:"fileName"`
	MimeType     string `json:"mimeType"`
	FileSize     int64  `json:"fileSize"`
}

// DeliveryStatus counts how far a message has travelled to its recipients.
type DeliveryStatus struct {
	Sent      int64 `json:"sent"`
	Delivered int64 `json:"delivered"`
	Read      int64 `json:"read"`
}

// Message is a chat message as one customer sees it.
type Message struct {
	MessageID      int64           `json:"messageId"`
	SenderEmail    string          `json:"senderEmail"`
	SenderName     string          `json:"senderName"`
	Body           string          `json:"body"`
	BodyHTML       string          `json:"bodyHtml"`
	CreatedAt      string          `json:"createdAt"`
	EditedAt       *string         `json:"editedAt"`
	DeletedAt      *string         `json:"deletedAt"`
	DeliveredAt    *string         `json:"deliveredAt"`
	ReadAt         *string         `json:"readAt"`
	Attachments    []AttachmentRef `json:"attachments"`
	DeliveryStatus *DeliveryStatus `json:"deliveryStatus"`

	sentAt time.Time
	fedID  string
	gID    int64
}

// AttachmentData is a chat attachment with its bytes.
type AttachmentData struct {
	FileName string `json:"fileName"`
	MimeType string `json:"mimeType"`
	FileSize int64  `json:"fileSize"`
	FileData []byte `json:"fileData"`
}

// Presence is a user's availability.
type Presence struct {
	UserID         int64  `json:"userId"`
	Status         string `json:"status"`
	LastActivityAt string `json:"lastActivityAt"`
}

// TypingIndicator is an active typing notice in a chat.
type TypingIndicator struct {
	UserID    int64  `json:"userId"`
	UserName  string `json:"userName"`
	StartedAt string `json:"startedAt"`
	ExpiresAt string `json:"expiresAt"`
}

// NewAttachment is an attachment supplied when sending.
type NewAttachment struct {
	FileName string
	MimeType string
	FileData []byte
}

// rfc3339 formats a timestamp the way PHP's date('c') does, with an explicit
// +00:00 offset rather than Go's "Z", so responses stay byte-identical to the
// PHP backend while both are in service.
func rfc3339(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05-07:00") }

func rfc3339Ptr(t sql.NullTime) *string {
	if !t.Valid {
		return nil
	}
	s := rfc3339(t.Time)
	return &s
}

// ListChats returns the chats visible in a mailbox.
func (s *Service) ListChats(ctx context.Context, customerID, mailboxID int64, search string) ([]Chat, error) {
	// A chat with no messages sorts after every chat with some, as it did on
	// MySQL, where NULL sorts lowest; PostgreSQL needs NULLS LAST to agree. The
	// id breaks ties so both engines return one order.
	match, args := "TRUE", []any{customerID, mailboxID}
	if search != "" {
		var matchArgs []any
		match, matchArgs = s.db.Match("g_chat_message", store.ParseQuery(search))
		args = append(args, matchArgs...)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT "chat"."id", "chat"."g_chat_id", "chat"."muted", "chat"."notification_preference", `+
			`"g_chat"."type", "g_chat"."name", "g_chat"."created_at", `+
			`MAX("g_chat_message"."created_at") FROM "chat" `+
			`LEFT JOIN "g_chat" ON "chat"."g_chat_id" = "g_chat"."id" `+
			`LEFT JOIN "g_chat_message" ON "g_chat"."id" = "g_chat_message"."g_chat_id" `+
			`WHERE "chat"."customer_id" = ? AND "chat"."mailbox_id" = ? AND "chat"."deleted_at" IS NULL `+
			`AND `+match+` GROUP BY "chat"."id", "g_chat"."id" `+
			`ORDER BY MAX("g_chat_message"."created_at") DESC NULLS LAST, "g_chat"."created_at" DESC, `+
			`"chat"."id" DESC`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("list chats: %w", err)
	}
	defer rows.Close()

	var chats []Chat
	var chatIDs, gChatIDs []int64
	gChatByChat := map[int64]int64{}
	for rows.Next() {
		var c Chat
		var gChatID int64
		var name sql.NullString
		var createdAt sql.NullTime
		var lastMessageAt store.NullTime
		if err := rows.Scan(&c.ChatID, &gChatID, &c.Muted, &c.NotificationPreference,
			&c.Type, &name, &createdAt, &lastMessageAt); err != nil {
			return nil, fmt.Errorf("scan chat: %w", err)
		}
		if lastMessageAt.Valid {
			c.LastMessageAt = rfc3339(lastMessageAt.Time)
		}
		if name.Valid {
			v := name.String
			c.Name = &v
		}
		if createdAt.Valid {
			c.CreatedAt = rfc3339(createdAt.Time)
		}
		c.Participants = []ParticipantRef{}
		chats = append(chats, c)
		chatIDs = append(chatIDs, c.ChatID)
		gChatIDs = append(gChatIDs, gChatID)
		gChatByChat[c.ChatID] = gChatID
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list chats: %w", err)
	}
	if len(chats) == 0 {
		return []Chat{}, nil
	}

	inC := store.Placeholders(len(chatIDs))
	unread, err := store.SelectCounts(ctx, s.db,
		`SELECT "chat"."id", COUNT("chat_message"."id") FROM "chat_message" `+
			`LEFT JOIN "chat" ON "chat_message"."chat_id" = "chat"."id" `+
			`WHERE "chat"."customer_id" = ? AND "chat"."id" IN (`+inC+`) AND "chat_message"."read_at" IS NULL `+
			`GROUP BY "chat"."id"`,
		append([]any{customerID}, store.Args(chatIDs)...)...)
	if err != nil {
		return nil, fmt.Errorf("count unread chat messages: %w", err)
	}

	participants, err := s.participantsByChat(ctx, customerID, gChatIDs)
	if err != nil {
		return nil, err
	}
	previews, err := s.lastMessages(ctx, customerID, chatIDs)
	if err != nil {
		return nil, err
	}
	for i := range chats {
		chats[i].UnreadCount = unread[chats[i].ChatID]
		chats[i].LastMessage = previews[chats[i].ChatID]
		if p := participants[gChatByChat[chats[i].ChatID]]; p != nil {
			chats[i].Participants = p
		}
	}
	return chats, nil
}

// lastMessages returns the newest message of each chat, by chat id. It reads
// through the customer's own projections, so it never previews a message the
// customer did not receive, such as one sent before they joined.
func (s *Service) lastMessages(ctx context.Context, customerID int64, chatIDs []int64) (map[int64]*MessagePreview, error) {
	in := store.Placeholders(len(chatIDs))
	rows, err := s.db.QueryContext(ctx,
		`SELECT "chat_message"."chat_id", "g_chat_message"."id", `+
			`"g_chat_message"."sender_email", "g_chat_message"."sender_name", `+
			`"g_chat_message"."body", "g_chat_message"."created_at", `+
			`(SELECT COUNT(*) FROM "g_chat_attachment" `+
			`WHERE "g_chat_attachment"."g_chat_message_id" = "g_chat_message"."id") FROM "chat_message" `+
			`JOIN "g_chat_message" ON "chat_message"."g_chat_message_id" = "g_chat_message"."id" `+
			`WHERE "chat_message"."id" IN (SELECT MAX("chat_message"."id") FROM "chat_message" `+
			`JOIN "g_chat_message" ON "chat_message"."g_chat_message_id" = "g_chat_message"."id" `+
			`WHERE "chat_message"."customer_id" = ? AND "chat_message"."chat_id" IN (`+in+`) `+
			`AND "g_chat_message"."deleted_at" IS NULL GROUP BY "chat_message"."chat_id")`,
		append([]any{customerID}, store.Args(chatIDs)...)...)
	if err != nil {
		return nil, fmt.Errorf("list last chat messages: %w", err)
	}
	defer rows.Close()

	out := map[int64]*MessagePreview{}
	gByChat := map[int64]int64{}
	var gMessageIDs []int64
	for rows.Next() {
		var chatID, gMessageID int64
		var p MessagePreview
		var senderName sql.NullString
		var createdAt store.NullTime
		if err := rows.Scan(&chatID, &gMessageID, &p.SenderEmail, &senderName, &p.Body, &createdAt,
			&p.AttachmentCount); err != nil {
			return nil, fmt.Errorf("scan last chat message: %w", err)
		}
		p.SenderName = senderName.String
		if createdAt.Valid {
			p.CreatedAt = rfc3339(createdAt.Time)
		}
		out[chatID] = &p
		gByChat[chatID] = gMessageID
		gMessageIDs = append(gMessageIDs, gMessageID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list last chat messages: %w", err)
	}
	if len(gMessageIDs) == 0 {
		return out, nil
	}
	statuses, err := s.deliveryStatuses(ctx, gMessageIDs)
	if err != nil {
		return nil, err
	}
	for chatID, p := range out {
		if st, ok := statuses[gByChat[chatID]]; ok {
			p.DeliveryStatus = &st
		}
	}
	return out, nil
}

func (s *Service) participantsByChat(ctx context.Context, customerID int64, gChatIDs []int64) (map[int64][]ParticipantRef, error) {
	if len(gChatIDs) == 0 {
		return map[int64][]ParticipantRef{}, nil
	}
	in := store.Placeholders(len(gChatIDs))
	rows, err := s.db.QueryContext(ctx,
		`SELECT "g_chat_participant"."g_chat_id", "g_chat_participant"."email", `+
			`"g_chat_participant"."role", "contact"."name" FROM "g_chat_participant" `+
			`LEFT JOIN "contact" ON "g_chat_participant"."email" = "contact"."email" `+
			`AND "contact"."customer_id" = ? `+
			`WHERE "g_chat_participant"."g_chat_id" IN (`+in+`) AND "g_chat_participant"."left_at" IS NULL`,
		append([]any{customerID}, store.Args(gChatIDs)...)...)
	if err != nil {
		return nil, fmt.Errorf("list chat participants: %w", err)
	}
	defer rows.Close()

	out := map[int64][]ParticipantRef{}
	for rows.Next() {
		var gChatID int64
		var p ParticipantRef
		var name sql.NullString
		if err := rows.Scan(&gChatID, &p.Email, &p.Role, &name); err != nil {
			return nil, fmt.Errorf("scan participant: %w", err)
		}
		p.Name = name.String
		out[gChatID] = append(out[gChatID], p)
	}
	return out, rows.Err()
}

// AddChat creates a chat and gives every participant a projection.
//
// An address on a Domain that does not do chat is not made a member; the
// creator finds a notice from mailer-daemon in the new chat instead (RFC
// 14.1).
func (s *Service) AddChat(ctx context.Context, customerID, mailboxID int64,
	chatType string, name *string, participants []string) (int64, error) {
	var chatID int64
	addresses := make([]string, len(participants))
	for i, email := range participants {
		addresses[i] = store.Address(email)
	}
	participants = addresses
	noChat := s.withoutChat(ctx, participants)
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		creator, err := store.SelectString(ctx, tx,
			`SELECT "email" FROM "alias" WHERE "customer_id" = ? AND "mailbox_id" = ? LIMIT 1`,
			customerID, mailboxID)
		if err != nil {
			return fmt.Errorf("look up creator alias: %w", err)
		}
		if creator == "" {
			return nil
		}
		gChatID, err := store.Insert(ctx, tx,
			`INSERT INTO "g_chat" ("type", "name", "created_by_email") VALUES (?,?,?)`,
			chatType, name, creator)
		if err != nil {
			return fmt.Errorf("create chat: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO "g_chat_participant" ("g_chat_id", "email", "role") VALUES (?,?,'creator')`,
			gChatID, creator); err != nil {
			return fmt.Errorf("add creator: %w", err)
		}
		chatID, err = store.Insert(ctx, tx,
			`INSERT INTO "chat" ("customer_id", "mailbox_id", "g_chat_id") VALUES (?,?,?)`,
			customerID, mailboxID, gChatID)
		if err != nil {
			return fmt.Errorf("create chat projection: %w", err)
		}
		for _, email := range participants {
			if email == "" || email == creator || contains(noChat, email) {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO "g_chat_participant" ("g_chat_id", "email", "role") VALUES (?,?,'member')`,
				gChatID, email); err != nil {
				return fmt.Errorf("add participant %s: %w", email, err)
			}
			if err := projectChat(ctx, tx, gChatID, email); err != nil {
				return err
			}
		}
		// A group starts with its creator saying so, which is how its members
		// learn they are in it, and how another Domain will (RFC §14.3). A
		// direct chat says nothing until someone writes.
		if chatType == "group" && name != nil {
			creatorName, err := store.SelectString(ctx, tx,
				`SELECT "name" FROM "alias" WHERE "customer_id" = ? AND "email" = ? LIMIT 1`, customerID, creator)
			if err != nil {
				return fmt.Errorf("look up creator name: %w", err)
			}
			if creatorName == "" {
				creatorName = creator
			}
			if _, err := s.addMessage(ctx, tx, customerID, chatID,
				creatorName+" created the group "+*name, "", nil); err != nil {
				return err
			}
		}
		return noticeWithoutChat(ctx, tx, customerID, chatID, gChatID, creator, noChat, s.db.Now())
	})
	return chatID, err
}

// projectChat gives an address its own view of a chat, when it has a mailbox.
func projectChat(ctx context.Context, tx *sql.Tx, gChatID int64, email string) error {
	var participantCustomerID, mailboxID int64
	err := tx.QueryRowContext(ctx,
		`SELECT "mailbox"."customer_id", "mailbox"."id" FROM "alias" `+
			`JOIN "mailbox" ON "mailbox"."id" = "alias"."mailbox_id" `+
			`WHERE "alias"."email" = ? LIMIT 1`, email).Scan(&participantCustomerID, &mailboxID)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up participant mailbox: %w", err)
	}
	existing, err := store.SelectInt(ctx, tx,
		`SELECT "id" FROM "chat" WHERE "customer_id" = ? AND "g_chat_id" = ? LIMIT 1`,
		participantCustomerID, gChatID)
	if err != nil {
		return fmt.Errorf("look up chat projection: %w", err)
	}
	if existing != 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO "chat" ("customer_id", "mailbox_id", "g_chat_id") VALUES (?,?,?)`,
		participantCustomerID, mailboxID, gChatID); err != nil {
		return fmt.Errorf("create chat projection: %w", err)
	}
	return nil
}

// EditChat renames a chat or changes the caller's notification settings.
func (s *Service) EditChat(ctx context.Context, customerID, chatID int64,
	name *string, muted *bool, preference *string) (bool, error) {
	return true, s.db.Tx(ctx, func(tx *sql.Tx) error {
		if name != nil {
			gChatID, err := store.SelectInt(ctx, tx,
				`SELECT "g_chat_id" FROM "chat" WHERE "customer_id" = ? AND "id" = ? LIMIT 1`,
				customerID, chatID)
			if err != nil {
				return fmt.Errorf("look up chat: %w", err)
			}
			if gChatID == 0 {
				return nil
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE "g_chat" SET "name" = ? WHERE "id" = ?`, *name, gChatID); err != nil {
				return fmt.Errorf("rename chat: %w", err)
			}
		}
		if muted != nil {
			if _, err := tx.ExecContext(ctx,
				`UPDATE "chat" SET "muted" = ? WHERE "customer_id" = ? AND "id" = ?`,
				*muted, customerID, chatID); err != nil {
				return fmt.Errorf("mute chat: %w", err)
			}
		}
		if preference != nil {
			if _, err := tx.ExecContext(ctx,
				`UPDATE "chat" SET "notification_preference" = ? WHERE "customer_id" = ? AND "id" = ?`,
				*preference, customerID, chatID); err != nil {
				return fmt.Errorf("set notification preference: %w", err)
			}
		}
		return nil
	})
}

// DeleteChat hides a chat from the caller until the next message in it. Other
// participants keep theirs.
func (s *Service) DeleteChat(ctx context.Context, customerID, chatID int64) (bool, error) {
	n, err := store.Affected(ctx, s.db,
		`UPDATE "chat" SET "deleted_at" = ? WHERE "customer_id" = ? AND "id" = ?`,
		s.db.Now(), customerID, chatID)
	if err != nil {
		return false, fmt.Errorf("delete chat: %w", err)
	}
	return n > 0, nil
}

// ListParticipants returns the active members of a chat with their presence.
func (s *Service) ListParticipants(ctx context.Context, customerID, chatID int64) ([]Participant, error) {
	gChatID, err := store.SelectInt(ctx, s.db,
		`SELECT "g_chat_id" FROM "chat" WHERE "customer_id" = ? AND "id" = ? LIMIT 1`, customerID, chatID)
	if err != nil {
		return nil, fmt.Errorf("look up chat: %w", err)
	}
	if gChatID == 0 {
		return []Participant{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT "g_chat_participant"."id", "g_chat_participant"."email", "g_chat_participant"."role", `+
			`"g_chat_participant"."joined_at", "g_chat_participant"."left_at", "contact"."name", `+
			`"presence_status"."status" FROM "g_chat_participant" `+
			`LEFT JOIN "contact" ON "g_chat_participant"."email" = "contact"."email" `+
			`AND "contact"."customer_id" = ? `+
			`LEFT JOIN "user" ON "user"."username" = "g_chat_participant"."email" `+
			`LEFT JOIN "presence_status" ON "presence_status"."user_id" = "user"."id" `+
			`WHERE "g_chat_participant"."g_chat_id" = ? AND "g_chat_participant"."left_at" IS NULL `+
			`ORDER BY "g_chat_participant"."id"`,
		customerID, gChatID)
	if err != nil {
		return nil, fmt.Errorf("list participants: %w", err)
	}
	defer rows.Close()

	participants := []Participant{}
	for rows.Next() {
		var p Participant
		var joinedAt sql.NullTime
		var leftAt sql.NullTime
		var name, status sql.NullString
		if err := rows.Scan(&p.ParticipantID, &p.Email, &p.Role, &joinedAt, &leftAt, &name, &status); err != nil {
			return nil, fmt.Errorf("scan participant: %w", err)
		}
		p.Name = name.String
		p.Status = status.String
		if p.Status == "" {
			p.Status = "offline"
		}
		if joinedAt.Valid {
			p.JoinedAt = rfc3339(joinedAt.Time)
		}
		p.LeftAt = rfc3339Ptr(leftAt)
		participants = append(participants, p)
	}
	return participants, rows.Err()
}

// AddParticipant adds an address to a chat.
//
// An address on a Domain that does not do chat is not added: it returns 0,
// and the caller finds a notice from mailer-daemon in the chat (RFC 14.1).
func (s *Service) AddParticipant(ctx context.Context, customerID, chatID int64, email, role string) (int64, error) {
	email = store.Address(email)
	noChat := s.withoutChat(ctx, []string{email})
	var participantID int64
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		gChatID, err := store.SelectInt(ctx, tx,
			`SELECT "g_chat_id" FROM "chat" WHERE "customer_id" = ? AND "id" = ? LIMIT 1`, customerID, chatID)
		if err != nil {
			return fmt.Errorf("look up chat: %w", err)
		}
		if gChatID == 0 {
			return nil
		}
		if len(noChat) > 0 {
			adder, _, err := chatAlias(ctx, tx, customerID, chatID)
			if err != nil {
				return err
			}
			return noticeWithoutChat(ctx, tx, customerID, chatID, gChatID, adder, noChat, s.db.Now())
		}
		participantID, err = store.Insert(ctx, tx,
			`INSERT INTO "g_chat_participant" ("g_chat_id", "email", "role") VALUES (?,?,?)`,
			gChatID, email, role)
		if err != nil {
			return fmt.Errorf("add participant: %w", err)
		}
		if err := projectChat(ctx, tx, gChatID, email); err != nil {
			return err
		}
		if err := projectHistory(ctx, tx, gChatID, email, s.db.Now()); err != nil {
			return err
		}
		return s.announceJoin(ctx, tx, customerID, chatID, gChatID, email)
	})
	return participantID, err
}

// announceJoin tells a chat with members elsewhere that someone was added,
// with a message from whoever added them. That message is how every other
// Domain learns of it, and what brings the newcomer the history (RFC 14.5).
// A chat that stays on this Server says nothing, as before.
func (s *Service) announceJoin(ctx context.Context, tx *sql.Tx, customerID, chatID, gChatID int64, added string) error {
	if s.fed == nil {
		return nil
	}
	members, err := activeParticipants(ctx, tx, gChatID)
	if err != nil || !s.hasRemote(members) {
		return err
	}
	adder, adderName, err := chatAlias(ctx, tx, customerID, chatID)
	if err != nil {
		return err
	}
	if !contains(members, adder) {
		return &NotMemberError{Address: adder}
	}
	_, _, err = s.writeMessage(ctx, tx, outgoing{
		gChatID: gChatID, sender: adder, senderName: adderName,
		body: displayName(adderName, adder) + " added " + added, added: []string{added},
	})
	return err
}

// chatAlias is the address and name a customer speaks as in one of their
// chats: the alias of the mailbox the chat is in.
func chatAlias(ctx context.Context, tx *sql.Tx, customerID, chatID int64) (string, string, error) {
	var email, name string
	err := tx.QueryRowContext(ctx,
		`SELECT "alias"."email", "alias"."name" FROM "chat" `+
			`JOIN "alias" ON "alias"."customer_id" = "chat"."customer_id" AND "alias"."mailbox_id" = "chat"."mailbox_id" `+
			`WHERE "chat"."customer_id" = ? AND "chat"."id" = ? LIMIT 1`, customerID, chatID).Scan(&email, &name)
	if err != nil {
		return "", "", fmt.Errorf("look up chat alias: %w", err)
	}
	return email, name, nil
}

func displayName(name, email string) string {
	if name != "" {
		return name
	}
	return email
}

// projectHistory gives someone who joined a chat every message written in it
// before, as ADR 9 says a new participant sees all prior history. The messages
// are read, because nobody was waiting for them: joining a busy chat must not
// leave a wall of unread behind. A message they already have, from before they
// left and came back, is not given twice.
func projectHistory(ctx context.Context, tx *sql.Tx, gChatID int64, email string, now time.Time) error {
	var customerID, chatID int64
	err := tx.QueryRowContext(ctx,
		`SELECT "chat"."customer_id", "chat"."id" FROM "chat" `+
			`JOIN "alias" ON "alias"."customer_id" = "chat"."customer_id" `+
			`WHERE "alias"."email" = ? AND "chat"."g_chat_id" = ? LIMIT 1`, email, gChatID).Scan(&customerID, &chatID)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up chat projection: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO "chat_message" ("customer_id", "chat_id", "g_chat_message_id", "delivered_at", "read_at") `+
			`SELECT ?, ?, "g_chat_message"."id", ?, ? FROM "g_chat_message" `+
			`WHERE "g_chat_message"."g_chat_id" = ? AND "g_chat_message"."deleted_at" IS NULL `+
			`AND NOT EXISTS (SELECT 1 FROM "chat_message" "mine" WHERE "mine"."chat_id" = ? `+
			`AND "mine"."g_chat_message_id" = "g_chat_message"."id")`,
		customerID, chatID, now, now, gChatID, chatID); err != nil {
		return fmt.Errorf("project chat history: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE "chat" SET "last_read_message_id" = (SELECT MAX("id") FROM "g_chat_message" `+
			`WHERE "g_chat_id" = ? AND "deleted_at" IS NULL) WHERE "id" = ?`, gChatID, chatID); err != nil {
		return fmt.Errorf("advance read marker: %w", err)
	}
	return nil
}

// RemoveParticipant marks a member as having left. Their history stays.
//
// In a chat with members elsewhere, leaving is said by the leaver's own
// Domain, with a message from them to everyone else, so only this Server's
// own people can be removed here (RFC 5.6, 14.5).
func (s *Service) RemoveParticipant(ctx context.Context, customerID, participantID int64) (bool, error) {
	removed := false
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		// The participant must be in a chat the caller can see.
		var gChatID int64
		var email string
		err := tx.QueryRowContext(ctx,
			`SELECT "g_chat_id", "email" FROM "g_chat_participant" WHERE "id" = ? AND "left_at" IS NULL `+
				`AND "g_chat_id" IN (SELECT "g_chat_id" FROM "chat" WHERE "customer_id" = ?) LIMIT 1`,
			participantID, customerID).Scan(&gChatID, &email)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return fmt.Errorf("look up participant: %w", err)
		}
		if s.remote(email) {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE "g_chat_participant" SET "left_at" = ? WHERE "id" = ?`, s.db.Now(), participantID); err != nil {
			return fmt.Errorf("remove participant: %w", err)
		}
		removed = true
		if s.fed == nil {
			return nil
		}
		remaining, err := activeParticipants(ctx, tx, gChatID)
		if err != nil || !s.hasRemote(remaining) {
			return err
		}
		name, err := store.SelectString(ctx, tx,
			`SELECT "name" FROM "alias" WHERE "email" = ? LIMIT 1`, email)
		if err != nil {
			return fmt.Errorf("look up leaver: %w", err)
		}
		_, _, err = s.writeMessage(ctx, tx, outgoing{
			gChatID: gChatID, sender: email, senderName: name,
			body: displayName(name, email) + " left the chat", left: []string{email},
		})
		return err
	})
	return removed, err
}

// ListMessages returns a chat's messages, newest first.
func (s *Service) ListMessages(ctx context.Context, customerID, chatID int64, search string) ([]Message, error) {
	match, args := "TRUE", []any{customerID, chatID}
	if search != "" {
		var matchArgs []any
		match, matchArgs = s.db.Match("g_chat_message", store.ParseQuery(search))
		args = append(args, matchArgs...)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT "chat_message"."id", "chat_message"."delivered_at", "chat_message"."read_at", `+
			`"g_chat_message"."id", "g_chat_message"."sender_email", "g_chat_message"."sender_name", `+
			`"g_chat_message"."body", "g_chat_message"."body_html", "g_chat_message"."created_at", `+
			`"g_chat_message"."edited_at", "g_chat_message"."deleted_at", "g_chat_message"."federation_id" `+
			`FROM "chat_message" `+
			`LEFT JOIN "g_chat_message" ON "chat_message"."g_chat_message_id" = "g_chat_message"."id" `+
			`WHERE "chat_message"."customer_id" = ? AND "chat_message"."chat_id" = ? `+
			`AND "g_chat_message"."deleted_at" IS NULL AND `+match+` ORDER BY "chat_message"."id" DESC`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("list chat messages: %w", err)
	}
	defer rows.Close()

	var messages []Message
	var gMessageIDs []int64
	gByMessage := map[int64]int64{}
	for rows.Next() {
		var m Message
		var gMessageID int64
		var bodyHTML sql.NullString
		var createdAt sql.NullTime
		var editedAt, deletedAt, deliveredAt, readAt sql.NullTime
		var fedID sql.NullString
		if err := rows.Scan(&m.MessageID, &deliveredAt, &readAt, &gMessageID, &m.SenderEmail,
			&m.SenderName, &m.Body, &bodyHTML, &createdAt, &editedAt, &deletedAt, &fedID); err != nil {
			return nil, fmt.Errorf("scan chat message: %w", err)
		}
		m.BodyHTML = bodyHTML.String
		if createdAt.Valid {
			m.CreatedAt = rfc3339(createdAt.Time)
			m.sentAt = createdAt.Time
		}
		m.fedID = fedID.String
		m.gID = gMessageID
		m.EditedAt = rfc3339Ptr(editedAt)
		m.DeletedAt = rfc3339Ptr(deletedAt)
		m.DeliveredAt = rfc3339Ptr(deliveredAt)
		m.ReadAt = rfc3339Ptr(readAt)
		m.Attachments = []AttachmentRef{}
		messages = append(messages, m)
		gMessageIDs = append(gMessageIDs, gMessageID)
		gByMessage[m.MessageID] = gMessageID
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list chat messages: %w", err)
	}
	if len(messages) == 0 {
		return []Message{}, nil
	}
	// One order on every Domain, however the messages arrived: by send time
	// in whole seconds, then by federation id (RFC 5.5, 14.4). A message
	// without an id, from before chat federated, keeps its place by arrival.
	sort.SliceStable(messages, func(i, j int) bool {
		a, b := messages[i], messages[j]
		if a.fedID == "" || b.fedID == "" {
			return a.MessageID > b.MessageID
		}
		return before(b.sentAt, b.fedID, a.sentAt, a.fedID)
	})

	gChatID, err := store.SelectInt(ctx, s.db,
		`SELECT "g_chat_id" FROM "chat" WHERE "customer_id" = ? AND "id" = ? LIMIT 1`, customerID, chatID)
	if err != nil {
		return nil, fmt.Errorf("look up chat: %w", err)
	}
	names, err := store.SelectPairs(ctx, s.db,
		`SELECT "g_chat_message"."sender_email", "contact"."name" FROM "g_chat_message" `+
			`LEFT JOIN "contact" ON "g_chat_message"."sender_email" = "contact"."email" `+
			`AND "contact"."customer_id" = ? WHERE "g_chat_message"."g_chat_id" = ?`,
		customerID, gChatID)
	if err != nil {
		return nil, fmt.Errorf("list sender names: %w", err)
	}

	attachments, err := s.attachmentsByMessage(ctx, gMessageIDs)
	if err != nil {
		return nil, err
	}
	statuses, err := s.deliveryStatuses(ctx, gMessageIDs)
	if err != nil {
		return nil, err
	}

	for i := range messages {
		if name := names[messages[i].SenderEmail]; name != "" {
			messages[i].SenderName = name
		}
		gID := gByMessage[messages[i].MessageID]
		if refs := attachments[gID]; refs != nil {
			messages[i].Attachments = refs
		}
		if st, ok := statuses[gID]; ok {
			s := st
			messages[i].DeliveryStatus = &s
		}
	}
	return messages, nil
}

func (s *Service) attachmentsByMessage(ctx context.Context, gMessageIDs []int64) (map[int64][]AttachmentRef, error) {
	in := store.Placeholders(len(gMessageIDs))
	rows, err := s.db.QueryContext(ctx,
		`SELECT "g_chat_message_id", "id", "file_name", "mime_type", "file_size" `+
			`FROM "g_chat_attachment" WHERE "g_chat_message_id" IN (`+in+`) ORDER BY "id"`,
		store.Args(gMessageIDs)...)
	if err != nil {
		return nil, fmt.Errorf("list chat attachments: %w", err)
	}
	defer rows.Close()

	out := map[int64][]AttachmentRef{}
	for rows.Next() {
		var gMessageID int64
		var a AttachmentRef
		if err := rows.Scan(&gMessageID, &a.AttachmentID, &a.FileName, &a.MimeType, &a.FileSize); err != nil {
			return nil, fmt.Errorf("scan chat attachment: %w", err)
		}
		out[gMessageID] = append(out[gMessageID], a)
	}
	return out, rows.Err()
}

// deliveryStatuses counts, per canonical message, how many recipients it
// reached and how many have read it.
func (s *Service) deliveryStatuses(ctx context.Context, gMessageIDs []int64) (map[int64]DeliveryStatus, error) {
	in := store.Placeholders(len(gMessageIDs))
	rows, err := s.db.QueryContext(ctx,
		`SELECT "g_chat_message_id", COUNT(*), `+
			`COUNT(CASE WHEN "delivered_at" IS NOT NULL THEN 1 END), `+
			`COUNT(CASE WHEN "read_at" IS NOT NULL THEN 1 END) `+
			`FROM "chat_message" WHERE "g_chat_message_id" IN (`+in+`) GROUP BY "g_chat_message_id"`,
		store.Args(gMessageIDs)...)
	if err != nil {
		return nil, fmt.Errorf("count delivery status: %w", err)
	}
	defer rows.Close()

	out := map[int64]DeliveryStatus{}
	for rows.Next() {
		var gMessageID int64
		var st DeliveryStatus
		if err := rows.Scan(&gMessageID, &st.Sent, &st.Delivered, &st.Read); err != nil {
			return nil, fmt.Errorf("scan delivery status: %w", err)
		}
		out[gMessageID] = st
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Members on other Domains have no copy here. Their Domain's 202 and its
	// receipts are recorded against their address instead (RFC 14.7).
	remote, err := s.db.QueryContext(ctx,
		`SELECT "g_chat_message_id", COUNT(*), `+
			`COUNT(CASE WHEN "status" IN ('delivered', 'read') THEN 1 END), `+
			`COUNT(CASE WHEN "status" = 'read' THEN 1 END) `+
			`FROM "message_status" WHERE "g_chat_message_id" IN (`+in+`) `+
			`AND NOT EXISTS (SELECT 1 FROM "alias" WHERE "alias"."email" = "message_status"."recipient_email") `+
			`GROUP BY "g_chat_message_id"`,
		store.Args(gMessageIDs)...)
	if err != nil {
		return nil, fmt.Errorf("count remote delivery status: %w", err)
	}
	defer remote.Close()
	for remote.Next() {
		var gMessageID int64
		var st DeliveryStatus
		if err := remote.Scan(&gMessageID, &st.Sent, &st.Delivered, &st.Read); err != nil {
			return nil, fmt.Errorf("scan remote delivery status: %w", err)
		}
		local := out[gMessageID]
		out[gMessageID] = DeliveryStatus{
			Sent: local.Sent + st.Sent, Delivered: local.Delivered + st.Delivered, Read: local.Read + st.Read,
		}
	}
	return out, remote.Err()
}

// NotMemberError refuses a message from someone who is not in the chat, for
// example because they left it.
type NotMemberError struct {
	Address string
}

func (e *NotMemberError) Error() string { return e.Address + " is not a member of this chat" }

// AddMessage sends a message to every active participant of a chat, restoring
// it for anyone who had deleted it.
func (s *Service) AddMessage(ctx context.Context, customerID, chatID int64,
	body, bodyHTML string, attachments []NewAttachment) (int64, error) {
	var messageID int64
	err := s.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		messageID, err = s.addMessage(ctx, tx, customerID, chatID, body, bodyHTML, attachments)
		return err
	})
	return messageID, err
}

// addMessage is AddMessage inside a transaction the caller holds. It answers
// 0 for a chat the caller cannot see, and a NotMemberError for one they are no
// longer in.
func (s *Service) addMessage(ctx context.Context, tx *sql.Tx, customerID, chatID int64,
	body, bodyHTML string, attachments []NewAttachment) (int64, error) {
	var gChatID, mailboxID int64
	err := tx.QueryRowContext(ctx,
		`SELECT "g_chat_id", "mailbox_id" FROM "chat" WHERE "customer_id" = ? AND "id" = ? LIMIT 1`,
		customerID, chatID).Scan(&gChatID, &mailboxID)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("look up chat: %w", err)
	}
	var senderEmail, senderName string
	err = tx.QueryRowContext(ctx,
		`SELECT "email", "name" FROM "alias" WHERE "customer_id" = ? AND "mailbox_id" = ? LIMIT 1`,
		customerID, mailboxID).Scan(&senderEmail, &senderName)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("look up sender alias: %w", err)
	}

	participants, err := activeParticipants(ctx, tx, gChatID)
	if err != nil {
		return 0, err
	}
	if !contains(participants, senderEmail) {
		return 0, &NotMemberError{Address: senderEmail}
	}
	_, messageID, err := s.writeMessage(ctx, tx, outgoing{
		gChatID: gChatID, sender: senderEmail, senderName: senderName,
		body: body, bodyHTML: bodyHTML, attachments: attachments,
	})
	return messageID, err
}

// outgoing is a message written here, by one of this Server's people.
type outgoing struct {
	gChatID            int64
	sender, senderName string
	body, bodyHTML     string
	attachments        []NewAttachment
	// left is the sender, when the message says they left; they are no
	// longer a participant and get no copy (RFC 14.5).
	left []string
	// added are the members this message adds, who get the history.
	added []string
}

// activeParticipants lists who is in a chat now.
func activeParticipants(ctx context.Context, tx *sql.Tx, gChatID int64) ([]string, error) {
	participants, err := store.SelectStrings(ctx, tx,
		`SELECT "email" FROM "g_chat_participant" WHERE "g_chat_id" = ? AND "left_at" IS NULL ORDER BY "id"`,
		gChatID)
	if err != nil {
		return nil, fmt.Errorf("list participants: %w", err)
	}
	return participants, nil
}

// writeMessage stores a message, gives every participant here a copy, and
// queues it for the participants elsewhere. It returns the canonical id and
// the sender's own copy, which is 0 for a sender who just left.
func (s *Service) writeMessage(ctx context.Context, tx *sql.Tx, m outgoing) (int64, int64, error) {
	var messageID int64
	participants, err := activeParticipants(ctx, tx, m.gChatID)
	if err != nil {
		return 0, 0, err
	}
	gChatID, senderEmail := m.gChatID, m.sender
	// The id is chosen with the send time and never changes, so the message
	// has one place in the chat on every Domain (RFC 5.5, 14.4).
	fedID, err := federation.NewUUID()
	if err != nil {
		return 0, 0, err
	}
	now := s.db.Now()
	gMessageID, err := store.Insert(ctx, tx,
		`INSERT INTO "g_chat_message" ("g_chat_id", "sender_email", "sender_name", "body", "body_html", `+
			`"created_at", "federation_id") VALUES (?,?,?,?,?,?,?)`,
		gChatID, senderEmail, m.senderName, m.body, nullable(m.bodyHTML), now, fedID)
	if err != nil {
		return 0, 0, fmt.Errorf("create chat message: %w", err)
	}
	for _, a := range m.attachments {
		if err := s.storeAttachment(ctx, tx, gMessageID, a); err != nil {
			return 0, 0, err
		}
	}

	for _, email := range participants {
		var participantCustomerID int64
		err := tx.QueryRowContext(ctx,
			`SELECT "customer_id" FROM "alias" WHERE "email" = ? LIMIT 1`, email).Scan(&participantCustomerID)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return 0, 0, fmt.Errorf("look up participant customer: %w", err)
		}
		participantChatID, err := store.SelectInt(ctx, tx,
			`SELECT "id" FROM "chat" WHERE "customer_id" = ? AND "g_chat_id" = ? LIMIT 1`,
			participantCustomerID, gChatID)
		if err != nil {
			return 0, 0, fmt.Errorf("look up participant chat: %w", err)
		}
		if participantChatID == 0 {
			continue
		}
		projectionID, err := store.Insert(ctx, tx,
			`INSERT INTO "chat_message" ("customer_id", "chat_id", "g_chat_message_id", "delivered_at") `+
				"VALUES (?,?,?,?)",
			participantCustomerID, participantChatID, gMessageID, now)
		if err != nil {
			return 0, 0, fmt.Errorf("create chat message projection: %w", err)
		}
		// Deleting a chat only hides it until someone writes in it again.
		if _, err := tx.ExecContext(ctx,
			`UPDATE "chat" SET "deleted_at" = NULL WHERE "id" = ? AND "deleted_at" IS NOT NULL`,
			participantChatID); err != nil {
			return 0, 0, fmt.Errorf("restore deleted chat: %w", err)
		}
		status := "delivered"
		if email == senderEmail {
			status = "read"
			if _, err := tx.ExecContext(ctx,
				`UPDATE "chat_message" SET "read_at" = ? WHERE "id" = ?`, now, projectionID); err != nil {
				return 0, 0, fmt.Errorf("mark own message read: %w", err)
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE "chat" SET "last_read_message_id" = ? WHERE "id" = ?`,
				gMessageID, participantChatID); err != nil {
				return 0, 0, fmt.Errorf("advance read marker: %w", err)
			}
			messageID = projectionID
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO "message_status" ("g_chat_message_id", "recipient_email", "status", "timestamp") `+
				"VALUES (?,?,?,?)", gMessageID, email, status, now); err != nil {
			return 0, 0, fmt.Errorf("record message status: %w", err)
		}
	}
	if err := s.federateMessage(ctx, tx, gMessageID, fedID, now, m, participants); err != nil {
		return 0, 0, err
	}
	return gMessageID, messageID, nil
}

// storeAttachment writes an attachment's bytes and its canonical row.
func (s *Service) storeAttachment(ctx context.Context, tx *sql.Tx, gMessageID int64, a NewAttachment) error {
	hash, err := s.blob.Put(a.FileData)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO "g_chat_attachment" ("g_chat_message_id", "file_name", "mime_type", `+
			`"file_size", "hash_md5") VALUES (?,?,?,?,?)`,
		gMessageID, a.FileName, a.MimeType, len(a.FileData), hash); err != nil {
		return fmt.Errorf("create chat attachment: %w", err)
	}
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// EditMessage rewrites a message the caller sent, within the edit window.
func (s *Service) EditMessage(ctx context.Context, customerID, messageID int64, body, bodyHTML string) (bool, error) {
	gMessageID, err := s.editableMessage(ctx, customerID, messageID)
	if err != nil || gMessageID == 0 {
		return false, err
	}
	n, err := store.Affected(ctx, s.db,
		`UPDATE "g_chat_message" SET "body" = ?, "body_html" = ?, "edited_at" = ? WHERE "id" = ?`,
		body, nullable(bodyHTML), s.db.Now(), gMessageID)
	if err != nil {
		return false, fmt.Errorf("edit chat message: %w", err)
	}
	return n > 0, nil
}

// DeleteMessage marks a message the caller sent as deleted, within the edit
// window. The body is retained for audit.
func (s *Service) DeleteMessage(ctx context.Context, customerID, messageID int64) (bool, error) {
	gMessageID, err := s.editableMessage(ctx, customerID, messageID)
	if err != nil || gMessageID == 0 {
		return false, err
	}
	n, err := store.Affected(ctx, s.db,
		`UPDATE "g_chat_message" SET "deleted_at" = ? WHERE "id" = ?`, s.db.Now(), gMessageID)
	if err != nil {
		return false, fmt.Errorf("delete chat message: %w", err)
	}
	return n > 0, nil
}

// editableMessage returns the canonical id of a message the caller may still
// change, or 0. It checks both authorship and the edit window.
func (s *Service) editableMessage(ctx context.Context, customerID, messageID int64) (int64, error) {
	var gMessageID int64
	var senderEmail string
	var createdAt time.Time
	err := s.db.QueryRowContext(ctx,
		`SELECT "g_chat_message"."id", "g_chat_message"."sender_email", "g_chat_message"."created_at" `+
			`FROM "chat_message" `+
			`JOIN "g_chat_message" ON "chat_message"."g_chat_message_id" = "g_chat_message"."id" `+
			`WHERE "chat_message"."customer_id" = ? AND "chat_message"."id" = ? LIMIT 1`,
		customerID, messageID).Scan(&gMessageID, &senderEmail, &createdAt)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("look up chat message: %w", err)
	}
	if s.db.Now().Sub(createdAt) > EditWindow {
		return 0, nil
	}
	// Only the author may edit, which the PHP does not check.
	owns, err := store.SelectInt(ctx, s.db,
		`SELECT "id" FROM "alias" WHERE "customer_id" = ? AND "email" = ? LIMIT 1`, customerID, senderEmail)
	if err != nil {
		return 0, fmt.Errorf("verify message author: %w", err)
	}
	if owns == 0 {
		return 0, nil
	}
	// A change cannot be carried to another Domain, so a message in a chat
	// with members elsewhere stays as it was sent (RFC 14.6).
	if s.fed != nil {
		members, err := store.SelectStrings(ctx, s.db,
			`SELECT "email" FROM "g_chat_participant" WHERE "g_chat_id" = `+
				`(SELECT "g_chat_id" FROM "g_chat_message" WHERE "id" = ?)`, gMessageID)
		if err != nil {
			return 0, fmt.Errorf("list chat members: %w", err)
		}
		if s.hasRemote(members) {
			return 0, nil
		}
	}
	return gMessageID, nil
}

// GetAttachment returns a chat attachment the caller can see.
func (s *Service) GetAttachment(ctx context.Context, customerID, attachmentID int64) (*AttachmentData, error) {
	var a AttachmentData
	var hash string
	err := s.db.QueryRowContext(ctx,
		`SELECT "g_chat_attachment"."file_name", "g_chat_attachment"."mime_type", `+
			`"g_chat_attachment"."file_size", "g_chat_attachment"."hash_md5" FROM "g_chat_attachment" `+
			`JOIN "chat_message" ON "chat_message"."g_chat_message_id" = "g_chat_attachment"."g_chat_message_id" `+
			`WHERE "g_chat_attachment"."id" = ? AND "chat_message"."customer_id" = ? LIMIT 1`,
		attachmentID, customerID).Scan(&a.FileName, &a.MimeType, &a.FileSize, &hash)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look up chat attachment: %w", err)
	}
	data, err := s.blob.Get(hash)
	if err != nil {
		return nil, err
	}
	a.FileData = data
	return &a, nil
}

// GetPresence returns the presence of the given users within the tenant.
func (s *Service) GetPresence(ctx context.Context, customerID int64, userIDs []int64) ([]Presence, error) {
	if len(userIDs) == 0 {
		return []Presence{}, nil
	}
	in := store.Placeholders(len(userIDs))
	rows, err := s.db.QueryContext(ctx,
		`SELECT "user_id", "status", "last_activity_at" FROM "presence_status" `+
			`WHERE "customer_id" = ? AND "user_id" IN (`+in+")",
		append([]any{customerID}, store.Args(userIDs)...)...)
	if err != nil {
		return nil, fmt.Errorf("get presence: %w", err)
	}
	defer rows.Close()

	known := map[int64]Presence{}
	for rows.Next() {
		var p Presence
		var lastActivity sql.NullTime
		if err := rows.Scan(&p.UserID, &p.Status, &lastActivity); err != nil {
			return nil, fmt.Errorf("scan presence: %w", err)
		}
		if lastActivity.Valid {
			p.LastActivityAt = rfc3339(lastActivity.Time)
			// A user who stopped reporting is stale, so derive the current
			// status rather than trusting a value nobody refreshed.
			p.Status = derive(p.Status, s.db.Now().Sub(lastActivity.Time))
		}
		known[p.UserID] = p
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get presence: %w", err)
	}

	out := make([]Presence, 0, len(userIDs))
	for _, id := range userIDs {
		if p, ok := known[id]; ok {
			out = append(out, p)
			continue
		}
		out = append(out, Presence{UserID: id, Status: "offline"})
	}
	return out, nil
}

// derive ages a stored status by how long the user has been idle: away after
// 10 minutes, offline after 15.
func derive(status string, idle time.Duration) string {
	if status == "offline" {
		return status
	}
	switch {
	case idle > 15*time.Minute:
		return "offline"
	case idle > 10*time.Minute:
		return "away"
	}
	return status
}

// SetPresence records the caller's availability.
func (s *Service) SetPresence(ctx context.Context, customerID, userID int64, status string) (bool, error) {
	switch status {
	case "online", "offline", "away":
	default:
		return false, nil
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO "presence_status" ("customer_id", "user_id", "status", "last_activity_at") `+
			`VALUES (?,?,?,?) ON CONFLICT ("user_id") DO UPDATE SET `+
			`"status" = "excluded"."status", "last_activity_at" = "excluded"."last_activity_at", `+
			`"updated_at" = "excluded"."last_activity_at"`,
		customerID, userID, status, s.db.Now())
	if err != nil {
		return false, fmt.Errorf("set presence: %w", err)
	}
	return true, nil
}

// GetTyping returns the unexpired typing indicators for a chat, excluding the
// caller's own.
func (s *Service) GetTyping(ctx context.Context, customerID, userID, chatID int64) ([]TypingIndicator, error) {
	gChatID, err := store.SelectInt(ctx, s.db,
		`SELECT "g_chat_id" FROM "chat" WHERE "customer_id" = ? AND "id" = ? LIMIT 1`, customerID, chatID)
	if err != nil {
		return nil, fmt.Errorf("look up chat: %w", err)
	}
	if gChatID == 0 {
		return []TypingIndicator{}, nil
	}
	// Expired rows are removed on read, which keeps the table from growing
	// without a separate sweeper.
	now := s.db.Now()
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM "typing_indicator" WHERE "expires_at" <= ?`, now); err != nil {
		return nil, fmt.Errorf("expire typing indicators: %w", err)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT "typing_indicator"."user_id", "user"."name", "typing_indicator"."started_at", `+
			`"typing_indicator"."expires_at" FROM "typing_indicator" `+
			`LEFT JOIN "user" ON "user"."id" = "typing_indicator"."user_id" `+
			`WHERE "typing_indicator"."g_chat_id" = ? AND "typing_indicator"."user_id" <> ? `+
			`AND "typing_indicator"."expires_at" > ?`,
		gChatID, userID, now)
	if err != nil {
		return nil, fmt.Errorf("get typing indicators: %w", err)
	}
	defer rows.Close()

	out := []TypingIndicator{}
	for rows.Next() {
		var t TypingIndicator
		var name sql.NullString
		var started, expires sql.NullTime
		if err := rows.Scan(&t.UserID, &name, &started, &expires); err != nil {
			return nil, fmt.Errorf("scan typing indicator: %w", err)
		}
		t.UserName = name.String
		if started.Valid {
			t.StartedAt = rfc3339(started.Time)
		}
		if expires.Valid {
			t.ExpiresAt = rfc3339(expires.Time)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// StartTyping starts or extends the caller's typing indicator.
func (s *Service) StartTyping(ctx context.Context, customerID, userID, chatID int64) (bool, error) {
	gChatID, err := store.SelectInt(ctx, s.db,
		`SELECT "g_chat_id" FROM "chat" WHERE "customer_id" = ? AND "id" = ? LIMIT 1`, customerID, chatID)
	if err != nil {
		return false, fmt.Errorf("look up chat: %w", err)
	}
	if gChatID == 0 {
		return false, nil
	}
	now := s.db.Now()
	n, err := store.Affected(ctx, s.db,
		`UPDATE "typing_indicator" SET "expires_at" = ? `+
			`WHERE "customer_id" = ? AND "g_chat_id" = ? AND "user_id" = ?`,
		now.Add(TypingTTL), customerID, gChatID, userID)
	if err != nil {
		return false, fmt.Errorf("extend typing indicator: %w", err)
	}
	if n > 0 {
		return true, nil
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO "typing_indicator" ("customer_id", "g_chat_id", "user_id", "started_at", "expires_at") `+
			"VALUES (?,?,?,?,?)",
		customerID, gChatID, userID, now, now.Add(TypingTTL)); err != nil {
		return false, fmt.Errorf("start typing indicator: %w", err)
	}
	return true, nil
}

// StopTyping clears the caller's typing indicator.
func (s *Service) StopTyping(ctx context.Context, customerID, userID, chatID int64) (bool, error) {
	gChatID, err := store.SelectInt(ctx, s.db,
		`SELECT "g_chat_id" FROM "chat" WHERE "customer_id" = ? AND "id" = ? LIMIT 1`, customerID, chatID)
	if err != nil {
		return false, fmt.Errorf("look up chat: %w", err)
	}
	if gChatID == 0 {
		return false, nil
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM "typing_indicator" WHERE "customer_id" = ? AND "g_chat_id" = ? AND "user_id" = ?`,
		customerID, gChatID, userID); err != nil {
		return false, fmt.Errorf("stop typing indicator: %w", err)
	}
	return true, nil
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}
