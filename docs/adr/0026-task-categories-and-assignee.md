# 26. Categories and an assignee on tasks

Status: accepted
Date: 2026-12-17
Source: `../webmail-federation/project_rfc.md` (§16.3, §16.7)

## Context

To Do lets a task carry categories, coloured labels such as "Red category"
or "Errands", and in a shared list lets a member assign a task to one of the
members. Tasks as ADR 25 built them have neither, so todo4win and the web
client could not offer them, and a list shared across Domains could not say
who does what.

## Decision

A task revision carries `categories`, an array of names, and `assignee`, a
member's address or nobody. Both are the task's, as `important` and `due`
are: they travel whole with every revision (RFC §16.3), every member sees the
same, and the rule of §16.4 settles concurrent changes to them as it does any
other field. Both are optional on the wire, so a Domain that does not know
them yet still accepts the envelope, and protocol `0.3` stays as it is.

A category is only its name. Its colour is the client's: the clients share
one rule, a name that starts with a colour word gets that colour and any
other gets one from a hash of the name, so that a category looks the same in
todo4win and in the browser without a list of categories to keep in sync.

Only a member of the list can be assigned, which the Server checks when a
client sets it. Members change after the fact, so the Server shows an
assignee who is no longer a member as nobody rather than rewriting the
revision, and a task moved to another list keeps its assignee only if they
are a member there.

Migration 004 adds `categories` (a JSON array, `[]` for the revisions there
already) and `assignee` to `g_task_revision`.

## Consequences

- An "Assigned to me" smart list is a client's: the tasks whose `assignee` is
  one of the customer's addresses.
- Nothing notifies someone a task was assigned to them; that waits for push
  (ADR 25).
