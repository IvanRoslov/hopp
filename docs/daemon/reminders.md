---
kind: leaf
up: [[docs/daemon/README]]
verified: 2026-12-25 — against the code on branch reminders-watcher (heartbeat, remind, store, api, cli) and its go tests; facts 1, 6, 8 and 9 also by a live run of a Claude Code agent (Haiku) against a throwaway daemon, 2026-12-25
---

# Reminders: a text that comes back later

A model does nothing until a message arrives, so an agent that must return to something leaves itself a reminder, and the daemon hands the text back when its time comes.

### Setting one

1. A reminder is a text with a time, set by a session or a human with `hopp remind`: once after a delay (`--in 30m`, `48h`, `3d`), once at a set time (`--at "2026-12-28 10:00"`), or repeating (`--every "day 09:00"`, `"mon,thu 10:00"`). It is kept in the daemon's database, so it works in every harness, survives a daemon restart and costs no tokens until it is due.
2. It goes to the session that set it, or to the one named with `--to`, which a plain terminal must give. The recipient must be a session, in any state, or a mailbox; any other name is refused, so a mistyped name cannot swallow a reminder.
3. `hopp reminders` lists a session's own open reminders, everyone's with `--all` or outside a session, and `hopp reminders cancel <id>…` cancels them. A cancelled reminder whose message is already on its way may still arrive once.
4. One recipient may have at most 50 pending reminders and the next one is refused, against an agent that sets them in a loop. A retry or a rename may pass that number, because losing a reminder is worse.
5. A repeating reminder follows the daemon's local time zone as it was when the daemon started, so after the machine changes zone it keeps the old hours until the daemon is restarted. It keeps its clock time when daylight saving begins or ends, and a time the clock skips still fires once on its own date.

### Delivering it

6. The daemon looks for due reminders every 30 seconds and at its start, so one that fell due while the daemon was stopped or the Mac slept arrives late rather than never. The recipient reads `[hopp] Reminder #<id> (set <date>): <text>`, the date because the conversation that wrote it may be gone; it does not say who set it, also when that was someone else.
7. A recipient that is working is not interrupted, and one that is `blocked` or whose agent is gone from its pane cannot take text: the reminder waits until that changes.
8. When the recipient's session is not running, the reminder goes into the mailbox of that name and is closed there; without a mailbox it waits until the session runs again. No reminder ever starts an agent.
9. A reminder to a running session closes only when its message is `delivered`, that is, proved by the recipient's own journal (see [[docs/daemon/messaging]]). When the message fails, the reminder is sent again after a pause that starts at one minute and doubles up to a day, so a second copy is possible and a lost reminder is not.
10. A repeating reminder has one occurrence open at a time and its next time is counted from the moment that one is done, so repeats missed during a sleep or an absence arrive as one.
11. Reminders belong to the recipient's name: `hopp rm` deletes those of the removed session unless a mailbox of that name exists. The daemon can move the open ones to another name, which the app does when a long-lived agent is renamed (see [[docs/app/agents]]).

Code: [heartbeat](daemon/internal/heartbeat), [remind](daemon/internal/remind), [store](daemon/internal/store), [api](daemon/internal/api), [cli](daemon/internal/cli)
