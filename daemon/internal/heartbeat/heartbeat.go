// Package heartbeat implements hopp's periodic sweeps. The stuck-children
// summary detects stalled children of each live session and — if the parent
// itself isn't currently active — sends it a summary message so it can act
// (unblock, restart or replace them) without waiting for a human to notice.
// The watcher sweep tells a session's watcher when the session dies or stalls.
// The reminder check delivers reminders that have fallen due.
package heartbeat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/IvanRoslov/hopp/internal/activity"
	"github.com/IvanRoslov/hopp/internal/bus"
	"github.com/IvanRoslov/hopp/internal/config"
	"github.com/IvanRoslov/hopp/internal/store"
)

// Heartbeat runs the periodic sweeps.
type Heartbeat struct {
	st          *store.Store
	bus         *bus.Bus
	cfg         *config.Config
	getActivity func(sessionID string) (activity.State, bool)
	wake        func(to string)

	// nowFunc returns the current time; overridable by tests.
	nowFunc func() time.Time

	mu       sync.Mutex
	lastSent map[string]time.Time

	// told holds, per live parent and child, the stall the parent was last
	// told of. It is kept in memory only, so a daemon restart costs one extra
	// summary, and only Tick touches it.
	told map[string]map[string]toldStall
}

// stall identifies one stall of a child: its activity, its last launch or
// restore, and the time the activity is from, which stands still while the child
// does (0 for exited, see stallOf).
type stall struct {
	activity string
	launched int64
	since    int64
}

// toldStall is a stall and the summary that told of it; messageID is 0 once
// that summary is known to have arrived.
type toldStall struct {
	stall
	messageID int64
}

// New builds a Heartbeat. getActivity is typically Monitor.Activity; wake is
// typically Queue.Wake. Messages are delivered via st.AddMessage directly
// (mirroring the enqueue pattern in internal/api/messages.go), decoupling
// this package from the concrete *queue.Queue type.
func New(st *store.Store, b *bus.Bus, cfg *config.Config, getActivity func(sessionID string) (activity.State, bool), wake func(to string)) *Heartbeat {
	return &Heartbeat{
		st:          st,
		bus:         b,
		cfg:         cfg,
		getActivity: getActivity,
		wake:        wake,
		nowFunc:     time.Now,
		lastSent:    make(map[string]time.Time),
		told:        make(map[string]map[string]toldStall),
	}
}

// Run runs Tick at cfg.HeartbeatInterval and TickReminders at
// reminderInterval, blocking until ctx is cancelled. Each sweeps once at once,
// and has its own goroutine so that a slow one does not hold up the other.
func (h *Heartbeat) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sweep(ctx, "reminders", reminderInterval, h.TickReminders)
	}()
	sweep(ctx, "tick", h.cfg.HeartbeatInterval, h.Tick)
	wg.Wait()
}

// sweep runs tick now and then every interval until ctx is cancelled.
func sweep(ctx context.Context, name string, interval time.Duration, tick func(context.Context) error) {
	run := func() {
		if err := tick(ctx); err != nil {
			slog.Error("heartbeat: "+name, "error", err)
		}
	}
	run()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// Tick runs a single pass of the heartbeat sweep over every live
// (spawning|running) session. A session without children has nothing to
// report. Then it tells the watchers of sessions that died or stalled.
func (h *Heartbeat) Tick(ctx context.Context) error {
	parents, err := h.st.ListSessions(store.SessionFilter{})
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}

	h.forgetParents(parents)
	for _, parent := range parents {
		if err := h.tickOne(parent); err != nil {
			slog.Error("heartbeat: tick parent", "parent", parent.ID, "error", err)
		}
	}
	if err := h.tickWatchers(); err != nil {
		return fmt.Errorf("watchers: %w", err)
	}
	return nil
}

// forgetParents drops what is remembered of parents that are no longer live.
func (h *Heartbeat) forgetParents(live []store.Session) {
	ids := make(map[string]bool, len(live))
	for _, s := range live {
		ids[s.ID] = true
	}
	gone := func(id string) bool { return !ids[id] }
	maps.DeleteFunc(h.told, func(id string, _ map[string]toldStall) bool { return gone(id) })
	h.mu.Lock()
	defer h.mu.Unlock()
	maps.DeleteFunc(h.lastSent, func(id string, _ time.Time) bool { return gone(id) })
}

// tickOne sends a single parent session a summary of all its stalled children
// when at least one of them is news to it. A parent that answers a summary
// without changing anything would otherwise be woken, and keep its tree looking
// busy, for ever.
func (h *Heartbeat) tickOne(parent store.Session) error {
	children, err := h.st.ListSessions(store.SessionFilter{Parent: parent.ID, All: true})
	if err != nil {
		return fmt.Errorf("list children: %w", err)
	}

	now := h.nowFunc()
	told, err := h.settleTold(parent.ID)
	if err != nil {
		return err
	}
	var stalledLines []string
	still := make(map[string]toldStall)
	news := make(map[string]stall)
	for _, c := range children {
		before, known := told[c.ID]
		line, stalled := stalledChildLine(c, now, h.cfg.ChildStallThreshold)
		if !stalled {
			// An empty activity says only that it cannot be read now, so the
			// stall may be the same one when it can.
			if known && liveSession(c) && c.Activity == "" {
				still[c.ID] = before
			}
			continue
		}
		stalledLines = append(stalledLines, line)
		st, err := h.stallOf(c)
		if err != nil {
			return err
		}
		if known && before.stall == st {
			still[c.ID] = before
		} else {
			news[c.ID] = st
		}
	}
	h.told[parent.ID] = still

	if len(news) == 0 {
		return nil
	}

	if state, known := h.getActivity(parent.ID); known && state == activity.Active {
		// The parent is actively working: don't interrupt it.
		return nil
	}

	// The parent or one of its children waits for the human: there is
	// nothing the parent can unblock, and each summary would only wake it.
	waiting, err := h.waitsForHuman(parent.ID, children)
	if err != nil {
		return fmt.Errorf("list open asks: %w", err)
	}
	if waiting {
		return nil
	}

	if !h.antiSpamOK(parent.ID, now, h.cfg.HeartbeatInterval) {
		return nil
	}

	body := buildSummary(parent.ID, stalledLines)
	msgID, err := h.st.AddMessage(store.Message{ToSession: parent.ID, Body: body})
	if err != nil {
		return fmt.Errorf("enqueue summary message: %w", err)
	}
	for id, st := range news {
		still[id] = toldStall{stall: st, messageID: msgID}
	}
	h.announce(parent.ID)

	h.mu.Lock()
	h.lastSent[parent.ID] = now
	h.mu.Unlock()

	if h.bus != nil {
		h.bus.Publish("session.children_summary_sent", parent.ID, map[string]any{
			"stalled": len(stalledLines),
		})
	}

	return nil
}

// settleTold returns what the parent was told, without the stalls whose
// summary failed or is no longer stored. One still on its way counts as told.
func (h *Heartbeat) settleTold(parentID string) (map[string]toldStall, error) {
	told := h.told[parentID]
	for id, t := range told {
		if t.messageID == 0 {
			continue
		}
		m, err := h.st.GetMessage(t.messageID)
		switch {
		case errors.Is(err, store.ErrNotFound), err == nil && m.Status == "failed":
			delete(told, id)
		case err != nil:
			return nil, fmt.Errorf("get summary message: %w", err)
		case m.Status == "delivered":
			t.messageID = 0
			told[id] = t
		}
	}
	return told, nil
}

// stallOf identifies the present stall of the stalled child c. The launch tells
// a stall after a restore from the one before it, also in a harness that goes on
// with the time of its old journal. An exited child has only the launch: the
// monitor stamps a dead Claude session with the current time on every poll.
func (h *Heartbeat) stallOf(c store.Session) (stall, error) {
	launched, _, err := h.st.LastLaunchTS(c.ID)
	if err != nil {
		return stall{}, fmt.Errorf("last launch of %s: %w", c.ID, err)
	}
	st := stall{activity: c.Activity, launched: launched}
	if activity.State(c.Activity) != activity.Exited {
		st.since = c.ActivityTS
	}
	return st, nil
}

// announce tells the bus and the queue about a message the daemon queued for
// to.
func (h *Heartbeat) announce(to string) {
	if h.bus != nil {
		h.bus.Publish("message.queued", to, map[string]any{"from": "", "to": to})
	}
	if h.wake != nil {
		h.wake(to)
	}
}

// waitsForHuman reports whether the parent or one of its children has an
// open ask.
func (h *Heartbeat) waitsForHuman(parentID string, children []store.Session) (bool, error) {
	ids := []string{parentID}
	for _, c := range children {
		ids = append(ids, c.ID)
	}
	for _, id := range ids {
		asks, err := h.st.ListAsks(store.AskFilter{Status: store.AskOpen, From: id})
		if err != nil {
			return false, err
		}
		if len(asks) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// liveSession reports whether s is still a live session — one that can
// still make progress or stall.
func liveSession(s store.Session) bool {
	return s.State == "spawning" || s.State == "running"
}

// stalledChildLine reports whether c counts as stalled and, if so, its
// summary line. Only a live session (State spawning/running) can stall: a
// killed or finished session keeps its last Activity forever and would
// otherwise be re-reported on every tick. Within a live session, a child is
// stalled if its activity is "exited" (its tmux pane died;
// store.Session.State stays "running" until the reconciler later promotes it
// to "errored", so State alone is not the field to check here), or if its
// activity is idle/blocked/waiting_input and it has been that way longer
// than threshold.
func stalledChildLine(c store.Session, now time.Time, threshold time.Duration) (string, bool) {
	if !liveSession(c) {
		return "", false
	}

	if activity.State(c.Activity) == activity.Exited {
		return fmt.Sprintf("- %s: exited", c.ID), true
	}

	switch activity.State(c.Activity) {
	case activity.Idle, activity.Blocked, activity.WaitingInput:
		if c.ActivityTS == 0 {
			return "", false
		}
		since := now.Sub(time.Unix(c.ActivityTS, 0))
		if since > threshold {
			mins := int(since.Minutes())
			return fmt.Sprintf("- %s: %s %dm", c.ID, c.Activity, mins), true
		}
	}
	return "", false
}

// antiSpamOK reports whether more than window has passed since the last
// message sent under key (or none has ever been sent). key is a parent
// session id.
func (h *Heartbeat) antiSpamOK(key string, now time.Time, window time.Duration) bool {
	h.mu.Lock()
	last, ok := h.lastSent[key]
	h.mu.Unlock()
	if !ok {
		return true
	}
	return now.Sub(last) > window
}

// buildSummary assembles the summary message body.
func buildSummary(parentID string, stalledLines []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[hopp] Session %s status:\n", parentID)
	for _, l := range stalledLines {
		b.WriteString(l)
		b.WriteString("\n")
	}
	b.WriteString("Act autonomously: unblock, restart or replace stalled sessions.")
	return b.String()
}
