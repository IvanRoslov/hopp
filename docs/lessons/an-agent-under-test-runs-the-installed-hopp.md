---
id: an-agent-under-test-runs-the-installed-hopp
date: 2026-12-25
services: ["[[docs/daemon/README]]", "[[docs/app/README]]"]
source: branch reminders-watcher, the live check of hopp remind
status: consolidated
consolidated-into: ["[[docs/playbooks/verify-a-change]]"]
---

## What happened

A live check asked an agent on a throwaway daemon to remind itself of something. The agent ran `hopp remind` at once and got `unknown command "remind"`, looked at `hopp --help`, and used Claude Code's own scheduler instead. The word it had to write could have appeared in the file all the same, without any hopp reminder.

## Why / root cause

The agent's `hopp` was `/opt/homebrew/bin/hopp`, a link to the build of the main checkout, not the binary under test. The session had been launched with `--env PATH=<worktree>/bin:…`, but Claude Code runs its commands in a shell that reads the user's profile, and the installed `hopp` came first again. `HOPP_HOME` was right, so only the program was wrong.

## What to do now

Before trusting a live check of a new `hopp` command, make the agent's own shell find the binary under test, and prove the result by the daemon's record and the agent's journal, not by the final file. For Claude Code, a `SessionStart` hook in the scratch folder's `.claude/settings.json` that appends `export PATH=<worktree>/bin:$PATH` to `$CLAUDE_ENV_FILE` works. Process half: the "An agent under test must run the build under test" rule in [[docs/playbooks/verify-a-change]].
