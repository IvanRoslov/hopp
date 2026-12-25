---
kind: leaf
up: [[docs/daemon/README]]
verified: 2026-12-25 — against the code on branch reminders-watcher (heartbeat, session, store, api, cli) and its go tests; a lost tmux session told once, also across a daemon restart, by a live run against a throwaway daemon, 2026-12-25
---

# The watcher of a session

An agent that starts a piece of work is often not the parent of the session that does it, so the summary a parent gets (see [[docs/daemon/activity]]) never reaches it. A watcher is the name that hears instead.

1. A session may name one watcher at launch (`hopp run --watcher <id>`): a session, in any state, or a mailbox; an unknown name refuses the launch. The daemon knows only the name, not why it watches, and children do not inherit it.
2. The watcher is told that the session died when it became `errored`, also by the reconcile at daemon start, or when its agent or its tmux session is gone while its state stays `running`.
3. It is told that the session stalled when the session waits (`idle`, `blocked`, `waiting_input`, or an activity the daemon cannot tell) and nothing in its whole tree has been active for over an hour, a restore counting as activity.
4. It is not told of a stall while any descendant works or any session of the tree has an open ask, since then the work goes on or the human has it. It is never told that a session was killed or ended as done, because somebody did that on purpose.
5. Each episode is told once, and what was told is stored with the session, so neither the next sweep nor a daemon restart repeats it. A stall ends when something in the tree works again or the session is restored, a death only when the dead session is live again; a session that dies after a stall is reported once more, since a death is news.
6. The check runs every `heartbeat_interval` (5 minutes), and the notice travels as a reminder (see [[docs/daemon/reminders]]): it waits for a busy watcher, goes to the mailbox of one that is off, is retried when its message fails, and does not count towards the limit of 50.
7. A watcher that is neither a session nor a mailbox any more is told nothing. Moving the reminders of a renamed session to its new name also moves the sessions it watches.

Code: [heartbeat](daemon/internal/heartbeat), [session](daemon/internal/session), [store](daemon/internal/store), [api](daemon/internal/api), [cli](daemon/internal/cli)
