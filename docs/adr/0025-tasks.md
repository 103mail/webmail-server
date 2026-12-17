# 25. Tasks

Status: accepted
Date: 2026-12-17
Source: `../webmail-federation/project_rfc.md` (§16)

## Context

Microsoft retires its To Do apps on June 30, 2027, and offers personal
accounts no replacement. What people use To Do for most is a shared list,
such as the groceries a household keeps together, then My Day, reminders,
repeating tasks and steps. todo4win, a native Windows clone of To Do, keeps
everything in one file on one computer, so it can neither sync between
devices nor share a list, and it has no phone app.

103mail already has accounts, a web client that runs on a phone, and
federation between Domains. Adding tasks to it gives todo4win a server to
sync with and gives 103mail users To Do in the browser, and lists can be
shared with anyone on a Webmail Domain, as mail, chat and meetings are.

## Decision

Tasks are a fourth group of the API, `task`, beside `email`, `calendar` and
`chat`, with the same shape: `/api/v1/task/{entity}/{id}`, a bearer token, a
JSON or form body. They cross Domains as RFC §16 describes. The Server
advertises `tasks: true` once all of §16 is in.

**A list belongs to a mailbox**, as a calendar does (ADR 14): its owner is the
mailbox's default address, and sharing adds addresses. A customer sees the
lists of all their mailboxes.

**Every customer has a default list**, Tasks, as To Do does. The Server makes
it in the default mailbox the first time a client asks for the lists or the
change feed, and records it in `customer.default_task_list_id`. That column
is set by a conditional update (`WHERE default_task_list_id IS NULL`) in the
transaction that makes the list, so when two clients start at once one
transaction makes it and the other rolls back. The default list can be
shared and renamed, but not deleted. For the members it is shared with it is
a list like any other (`isDefault` is false for them).

**Canonical rows are never updated** (ADR 3), as for meetings (ADR 22):

- `g_task_list`: `federation_id`, `owner_email`, `owner_name`, `created_at`.
- `g_task_list_revision`: `g_task_list_id`, `revision` (unique per list),
  `status` (`active`, `deleted`), `name`, `changed_at`, `created_at`.
- `g_task_list_member`: `g_task_list_revision_id`, `email`. A revision lists
  every member, so who is a member is read from the latest revision alone.
- `g_task`: `federation_id`, `g_task_list_id`, `created_by`, `created_at`.
- `g_task_revision`: `g_task_id`, `revision_id` (UUIDv7, unique), `status`,
  `title`, `notes` (the task's note; DBML tools treat a column named `note`
  as a comment), `is_important`, `is_done`, `done_at`, `due_date`
  (`YYYY-MM-DD`, a date without a zone, as To Do has it), `repeat` and `steps`
  as the JSON of RFC §16.3, `position`, `changed_at`, `changed_by`,
  `created_at` (when it was stored here). `changed_at` is kept as the
  wire's text, with milliseconds, because the winner compares it to the
  millisecond and timestamps are stored to the second.

A task is its winning revision (RFC §16.4): the latest `changed_at`, then the
highest `revision_id`, and deleted once any revision is. The history of a
task is every revision, which is also what an undo or a "who changed this"
would read.

**What is a user's own is a projection**, and not federated (RFC §16.7):

- `task_list`: one per mailbox that holds a list: `customer_id`,
  `mailbox_id`, `g_task_list_id`, `task_group_id`, `position`, `theme`,
  `sort_by`, `sort_reverse`, `hide_completed`, `deleted_at` (set when the
  list is deleted, left or the mailbox removed from it). Its id is the
  `listId` of the API.
- `task_group`: a customer's groups of lists, `name`, `position`,
  `collapsed`, `deleted_at`.
- `task`: per mailbox and task, created when first needed: `my_day` (the
  date it was added to My Day), `my_day_at`, `remind_at`, `reminded_at`
  (when a device showed the reminder, so the customer's other devices do
  not; the API's `remindedAt`, cleared when `remindAt` changes).
- `task_change`: one row per change a customer should see, whoever made it
  and whichever Domain it came from: `customer_id`, `entity` (`list`,
  `task`, `group`), `ref_id`. Its id only goes up, and it is the cursor of
  `GET /task/change/{customerId}?since=`, which is how clients sync.

The `taskId` of the API is the `g_task` id, checked against the customer's
`task_list` rows, so that it is the same for every member on this Server and
a task keeps its id when its list is renamed or shared.

**Clients choose ids for new things.** `POST /task/task` and `POST
/task/list` accept a `federationId` (UUIDv7) from the client and return the
existing row when it is already there, so that a client that lost the answer
can send the same request again. todo4win creates tasks offline and relies on
this. Steps carry an `id` chosen by the client, a UUIDv7 as RFC §16.3 has it.

**Moving is deleting and creating.** A `PUT` with another `listId` deletes
the task in its list and creates a new one, with a new `taskId` and
`federationId`, in the other (RFC §16.3). The old task shows in the change
feed as deleted.

**Changes carry their own time.** `PUT /task/task/{id}` accepts `changedAt`,
when the user made the change, which an offline client sends later. The
Server stores it, capped at its own clock, and the winner is chosen by RFC
§16.4 as if the change had come from another Domain. A client that sends no
`changedAt` gets the Server's time. Client clocks are not to be trusted, so a
client also sends `sentAt`, its own clock at the moment of sending, and the
Server moves `changedAt` by how far that is off from its own clock. Without
it, a device whose clock runs a few minutes behind would see its edits lose
to the change it was editing and vanish.

**Repeating is the client's.** Completing a repeating task makes the next one,
as To Do does. The client that completes it does this, with two requests,
because the next due date depends on the user's calendar and the client
already has the rule (todo4win's `store.Repeat`). The Server stores both and
sends both.

**Smart lists are the client's.** My Day, Important, Planned, All and
Completed are views the client computes from the tasks it has. The Server
stores only what a view needs: `myDay`, `isImportant`, `dueDate`,
`remindAt`.

**Reminders are the client's**, for now. The Server stores `remindAt` per
user and does not send them: email would be the only way, and a reminder
that names the task is content (ADR 4). todo4win shows them as Windows
notifications; the web client shows them while it is open.

**Clients poll.** The change feed is cheap, and both clients poll it every
30 seconds and when they gain focus. Pushing a `task` frame over the chat
WebSocket is left for later.

## Consequences

- A shared list costs a revision row per change; a list that is edited a lot
  grows, as a busy thread does. Retention can prune revisions that do not win
  later, as it prunes nothing today.
- Two members changing different fields of one task at the same moment lose
  one change (RFC §16.4). Per-field merging was left out for a simpler rule
  every Domain can apply the same way.
- todo4win's import of Microsoft's export, when it exists, also gives
  103mail users a way in, through todo4win's sync.
