package heartbeat

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/IvanRoslov/hopp/internal/activity"
	"github.com/IvanRoslov/hopp/internal/store"
)

// watcherStall is how long a session and all its descendants must have been
// quiet before its watcher is told. It is longer than the parent's threshold,
// so that the parent has had time to act on its own summary.
const watcherStall = 60 * time.Minute

// tickWatchers tells the watcher of each session that died or stalled. What
// was told is stored with the session, so each episode is told once, across
// restarts too. An episode ends when anything in the session's tree works again,
// also when that was too short for a sweep to see, or when a dead session is
// live again; a session that dies after a stall is reported once more.
func (h *Heartbeat) tickWatchers() error {
	sessions, err := h.st.ListSessions(store.SessionFilter{All: true})
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}
	asks, err := h.st.ListAsks(store.AskFilter{Status: store.AskOpen})
	if err != nil {
		return fmt.Errorf("list open asks: %w", err)
	}
	children := make(map[string][]store.Session)
	for _, s := range sessions {
		children[s.ParentID] = append(children[s.ParentID], s)
	}
	asking := make(map[string]bool)
	for _, a := range asks {
		asking[a.FromSession] = true
	}

	for _, s := range sessions {
		if s.Watcher == "" {
			continue
		}
		if err := h.watchOne(s, children, asking); err != nil {
			slog.Error("heartbeat: watch session", "session", s.ID, "watcher", s.Watcher, "error", err)
		}
	}
	return nil
}

// watchOne reports what is newly wrong with s, or ends the reported episode of
// a session that is well again.
func (h *Heartbeat) watchOne(s store.Session, children map[string][]store.Session, asking map[string]bool) error {
	tree := treeOf(s, children)
	kind := deathOf(s)
	switch s.WatchReported {
	case "":
		if kind == "" && awaitsInput(s, tree, asking) {
			quiet, err := h.quietFor(tree, false)
			if err != nil {
				return err
			}
			if quiet > watcherStall {
				kind = store.WatchStalled
			}
		}
	case store.WatchStalled:
		// Death comes first: it is recent too, and must not pass for work.
		if kind == "" {
			if !liveSession(s) {
				return nil
			}
			quiet, err := h.quietFor(tree, true)
			if err != nil {
				return err
			}
			if working(s) || quiet < watcherStall {
				return h.st.ClearWatchReport(s.ID)
			}
			return nil
		}
	default:
		// It had died. Whatever follows is the same death until it is live again.
		if kind == "" && liveSession(s) {
			return h.st.ClearWatchReport(s.ID)
		}
		return nil
	}
	if kind == "" {
		return nil
	}

	exists, err := h.recipientExists(s.Watcher)
	if err != nil || !exists {
		return err
	}
	return h.st.ReportToWatcher(s.ID, kind, watchNotice(s.ID, kind))
}

// deathOf returns how s died, or "". A killed or done session was closed on
// purpose, which is no trouble.
func deathOf(s store.Session) string {
	switch {
	case s.State == "errored":
		return store.WatchErrored
	case liveSession(s) && activity.State(s.Activity) == activity.Exited:
		return store.WatchExited
	}
	return ""
}

// awaitsInput reports whether the live session s, the root of tree, waits for
// input while nobody in tree is at work or waits for the human. If it stays so
// for watcherStall, s has stalled.
func awaitsInput(s store.Session, tree []store.Session, asking map[string]bool) bool {
	if !liveSession(s) {
		return false
	}
	switch activity.State(s.Activity) {
	case activity.Idle, activity.Blocked, activity.WaitingInput:
	case "":
		// Unknown, as after a launch that never came up: nothing says it works.
	default:
		return false
	}
	for _, member := range tree {
		if working(member) || asking[member.ID] {
			return false
		}
	}
	return true
}

// working reports whether s is at work now. An ended session keeps its last
// activity, so only a live one can be.
func working(s store.Session) bool {
	return liveSession(s) && activity.State(s.Activity) == activity.Active
}

// treeOf returns s and all its descendants, s first.
func treeOf(s store.Session, children map[string][]store.Session) []store.Session {
	tree := []store.Session{s}
	// seen guards against a cycle of parents.
	seen := map[string]bool{s.ID: true}
	for i := 0; i < len(tree); i++ {
		for _, c := range children[tree[i].ID] {
			if !seen[c.ID] {
				seen[c.ID] = true
				tree = append(tree, c)
			}
		}
	}
	return tree
}

// quietFor is how long ago anything last happened in tree. Ended members count
// too: the root may still be reading the result of one that just finished. The
// root's last launch counts as well, because the monitor may give a restored
// session the time of its old journal. With onlyKnown a member whose activity is
// empty does not count: the monitor stamps an unreadable journal with the
// current time on every poll, which proves no work.
func (h *Heartbeat) quietFor(tree []store.Session, onlyKnown bool) (time.Duration, error) {
	var newest int64
	for _, member := range tree {
		if onlyKnown && member.Activity == "" {
			continue
		}
		newest = max(newest, member.ActivityTS)
	}
	launched, _, err := h.st.LastLaunchTS(tree[0].ID)
	if err != nil {
		return 0, fmt.Errorf("last launch: %w", err)
	}
	newest = max(newest, launched)
	if newest == 0 {
		// Never seen active, and its launch event is no longer kept.
		newest = tree[0].CreatedAt
	}
	return h.nowFunc().Sub(time.Unix(newest, 0)), nil
}

// recipientExists reports whether name is a session, in any state, or a
// mailbox.
func (h *Heartbeat) recipientExists(name string) (bool, error) {
	_, err := h.st.GetSession(name)
	if errors.Is(err, store.ErrNotFound) {
		return h.st.HasMailbox(name)
	}
	return err == nil, err
}

// watchNotice is what the watcher reads. The commands it names are advice: the
// daemon does not know whether the session works on a task.
func watchNotice(id, kind string) string {
	if kind == store.WatchStalled {
		return fmt.Sprintf("Session %s and its workers have been idle for over an hour. It may be finished or stuck: check it with hopp chat %s, then write to it or close the task.", id, id)
	}
	return fmt.Sprintf("Session %s ended with an error (%s). See it with hopp ls --all and hopp task ls; restart it or tell the human.", id, kind)
}
