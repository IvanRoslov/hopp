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

// The kinds of trouble a watcher is told of, as stored in watch_reported.
const (
	watchErrored = "errored"
	watchExited  = "exited"
	watchStalled = "stalled"
)

// tickWatchers tells the watcher of each session that died or stalled. What
// was told is stored with the session, so each episode is told once, across
// restarts too.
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

// watchOne ends the reported episode of a session that is well again, or
// reports a new one.
func (h *Heartbeat) watchOne(s store.Session, children map[string][]store.Session, asking map[string]bool) error {
	if s.WatchReported != "" {
		if episodeOver(s) {
			return h.st.ClearWatchReport(s.ID)
		}
		return nil
	}

	kind := h.troubleOf(s, children, asking)
	if kind == "" {
		return nil
	}
	exists, err := h.recipientExists(s.Watcher)
	if err != nil || !exists {
		return err
	}
	return h.st.ReportToWatcher(s.ID, kind, watchNotice(s.ID, kind))
}

// episodeOver reports whether the trouble s was reported for has ended: it
// works again, or it had died and is live again.
func episodeOver(s store.Session) bool {
	if !liveSession(s) {
		return false
	}
	switch activity.State(s.Activity) {
	case activity.Active:
		return true
	case activity.Exited:
		return false
	}
	return s.WatchReported == watchErrored || s.WatchReported == watchExited
}

// troubleOf returns what is wrong with s, or "". A killed or done session was
// closed on purpose and is never in trouble.
func (h *Heartbeat) troubleOf(s store.Session, children map[string][]store.Session, asking map[string]bool) string {
	if s.State == "errored" {
		return watchErrored
	}
	if !liveSession(s) {
		return ""
	}
	switch activity.State(s.Activity) {
	case activity.Exited:
		return watchExited
	case activity.Idle, activity.Blocked, activity.WaitingInput:
		if h.treeStalled(s, children, asking) {
			return watchStalled
		}
	}
	return ""
}

// treeStalled reports whether nothing has happened in s and its descendants
// for watcherStall, and none of them waits for the human. Ended descendants
// count too: s may still be reading the result of one that just finished.
func (h *Heartbeat) treeStalled(s store.Session, children map[string][]store.Session, asking map[string]bool) bool {
	var newest int64
	// seen guards against a cycle of parents.
	seen := map[string]bool{s.ID: true}
	for tree := []store.Session{s}; len(tree) > 0; tree = tree[1:] {
		member := tree[0]
		// An ended session keeps its last activity, so only a live one is at work.
		working := liveSession(member) && activity.State(member.Activity) == activity.Active
		if working || asking[member.ID] {
			return false
		}
		newest = max(newest, member.ActivityTS)
		for _, c := range children[member.ID] {
			if !seen[c.ID] {
				seen[c.ID] = true
				tree = append(tree, c)
			}
		}
	}
	if newest == 0 {
		// Never seen active: it has been quiet since it was created.
		newest = s.CreatedAt
	}
	return h.nowFunc().Sub(time.Unix(newest, 0)) > watcherStall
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
	if kind == watchStalled {
		return fmt.Sprintf("Session %s and its workers have been idle for over an hour. It may be finished or stuck: check it with hopp chat %s, then write to it or close the task.", id, id)
	}
	return fmt.Sprintf("Session %s ended with an error (%s). See it with hopp ls --all and hopp task ls; restart it or tell the human.", id, kind)
}
