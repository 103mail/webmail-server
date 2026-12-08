# 24. Finishing chat federation

Status: accepted
Date: 2026-12-08

## Context

ADR 23 federated chat with four gaps against RFC §14, listed in its
consequences: an address on a Domain without chat was only found out when
its first envelope was refused, read receipts were not throttled, chat
envelopes counted against the inbound rate limit of mail, and two ids made
in the same millisecond could sort either way, so two messages written in
the same millisecond could be listed out of order.

## Decision

- **Ask the Domain before adding.** `AddChat` and `AddParticipant` look up the
  descriptor of each other Domain first, waiting at most 5 seconds as
  inviting someone to a meeting does. An address whose Domain says it does
  not do chat (no `chat`, or no `0.3`) is not made a member, and the person
  adding it finds a notice from `mailer-daemon` in their own copy of the chat
  at once, as RFC §14.1 asks; `AddParticipant` returns 0. A Domain that cannot
  be discovered in time is not held against its addresses: they are added as
  before, and a refusal still reaches the chat as a bounce. The outbox no
  longer sends chat to a peer that lists `0.3` but does not advertise chat.
- **One receipt per chat, reader and Destination every 3 seconds.** A receipt
  still queued, or owed, is superseded by the next one for the same chat,
  reader and peer, which takes over its recipients and the later of the two
  `up_to` (receipts are only cumulative for the writers they name). One that
  went out less than 3 seconds ago, or is on the wire, holds the next one
  back. A receipt's outbox row has its `g_chat` as `related_id`.
- **Chat has its own inbound limit.** `federation_inbox.kind` says which limit
  an accepted envelope counts against, `mail` or `chat`. Chat defaults to 600
  a minute and 100000 a day (`chatPerMinute`, `chatPerDay`). Meetings still
  count as mail.
- **Monotonic UUIDv7.** `NewUUID` keeps a 12-bit counter in `rand_a` (RFC 9562
  §6.2, method 1), seeded at random in its lower half each millisecond, and
  moves the timestamp ahead rather than going back when it rolls over or the
  clock does.

## Consequences

- The gaps ADR 23 lists are closed.
- Adding someone on another Domain can wait up to 5 seconds on its
  descriptor. A Domain pinned as doing chat is not asked again until its
  daily refresh; one pinned as not doing it is asked again on every add, as
  for a meeting, since it may have taken chat up since; one whose discovery
  failed is not asked again for an hour.
- Existing databases need `federation_inbox.kind` (default `mail`) and the
  index `sender_kind_received`.
- An address on no Webmail Domain at all looks like a Domain that is down,
  so it is still added and only bounced when its envelope runs out of time.
