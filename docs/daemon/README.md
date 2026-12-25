---
component: daemon
repo: this repo, `daemon/` (`daemon/cmd` and `daemon/internal`)
last-verified: 2026-12-25
kind: node
up: [[INDEX]]
verified: 2026-12-25 — reminders and the watcher against the code on branch reminders-watcher; the rest 2026-11-17 against the code on main (e9468d7); not-yet merged into boundaries fact 10
---

# daemon

The daemon manages tmux sessions that run agents. On `main` it launches, lists, stops, restores and removes them, delivers messages between them, tracks what each agent is doing, tells a parent when a child needs help, hands reminders back when they are due, and brings agents' questions to the human. The same `hopp` program reads the tool catalog.

1. What the daemon is, what it deliberately does not know (roles, git, scenarios), the `parent` relation, its own state in `~/.hopp`, and why it is a port of rocket rather than a rewrite. → [[docs/daemon/boundaries]]; the tool catalog the `hopp` program reads from files without the daemon: which tools exist, how to use them, which are paid or switched off. → [[docs/daemon/tools]]
2. How a session is launched, named, stopped, restored, reconciled after a daemon restart and removed so its id can be used again, the rule that keeps hopp off tmux sessions that are not its own, and what a launch writes into the folder. → [[docs/daemon/sessions]]; what a child takes from its parent at launch, labels and the folders it may launch in. → [[docs/daemon/children]]
3. How a message travels from one session to another: the three transports, when it is `accepted` and `delivered`, what holds it back, large messages, mailboxes for a session that is not running, and what the sender learns when it fails. → [[docs/daemon/messaging]]
4. How the daemon knows what each agent is doing, what a parent is told about a stuck or failed child, and how to follow the event log live. → [[docs/daemon/activity]]; who else is told when a session stalls or dies (`hopp run --watcher`) → [[docs/daemon/watcher]]
5. What the human sees and decides: the chat feed of a session, answering the question an agent's screen waits on, decision requests from agents (`hopp ask`), and `hopp waiting` as the one list of what waits for the human. → [[docs/daemon/human]]; notes a session posts to the human that wait for no answer (`hopp post`). → [[docs/daemon/posts]]; files a session publishes as immutable, versioned artifacts (`hopp artifact publish`). → [[docs/daemon/artifacts]]; lessons any agent or the human records for later. → [[docs/daemon/lessons]]
6. How many tokens each session and each tree of sessions used, per model, and when that is counted. → [[docs/daemon/usage]]
7. Texts an agent leaves itself, or another session, for later (`hopp remind`): when one is handed over, to whom, and what happens when it does not arrive. → [[docs/daemon/reminders]]
