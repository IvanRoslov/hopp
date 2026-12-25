package heartbeat

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/IvanRoslov/hopp/internal/activity"
	"github.com/IvanRoslov/hopp/internal/bus"
	"github.com/IvanRoslov/hopp/internal/config"
	"github.com/IvanRoslov/hopp/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hopp.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func testConfig() *config.Config {
	return &config.Config{
		HeartbeatInterval:   5 * time.Minute,
		ChildStallThreshold: 15 * time.Minute,
	}
}

// addSession inserts a session row; parentID may be empty.
func addSession(t *testing.T, st *store.Store, id, parentID, state, activityState string, activityTS int64) {
	t.Helper()
	if err := st.AddSession(store.Session{
		ID: id, ParentID: parentID, Agent: "claude-code", WorktreePath: "/wt/" + id,
		TmuxName: id, State: state, Activity: activityState, ActivityTS: activityTS,
	}); err != nil {
		t.Fatalf("AddSession(%s): %v", id, err)
	}
}

// fixedActivity returns a getActivity func returning a fixed state for every
// session, always "known".
func fixedActivity(state activity.State) func(string) (activity.State, bool) {
	return func(string) (activity.State, bool) {
		return state, true
	}
}

func unknownActivity(string) (activity.State, bool) {
	return "", false
}

func tick(t *testing.T, hb *Heartbeat) {
	t.Helper()
	if err := hb.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
}

// messagesTo returns the messages addressed to id.
func messagesTo(t *testing.T, st *store.Store, id string) []store.Message {
	t.Helper()
	msgs, err := st.ListMessages(id, 0)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var out []store.Message
	for _, m := range msgs {
		if m.ToSession == id {
			out = append(out, m)
		}
	}
	return out
}

func eventsOfType(t *testing.T, st *store.Store, typ string) []store.Event {
	t.Helper()
	evs, err := st.ListEvents(0, 1000, "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var out []store.Event
	for _, e := range evs {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func stale() int64 { return time.Now().Add(-20 * time.Minute).Unix() }

func TestSummaryGoesToParentOfStalledChild(t *testing.T) {
	st := openTestStore(t)
	b := bus.New(st)
	addSession(t, st, "p", "", "running", "idle", 0)
	addSession(t, st, "c1", "p", "running", "idle", stale())
	addSession(t, st, "c2", "p", "running", "active", time.Now().Unix())

	var woke []string
	hb := New(st, b, testConfig(), unknownActivity, func(to string) { woke = append(woke, to) })
	tick(t, hb)

	msgs := messagesTo(t, st, "p")
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	body := msgs[0].Body
	if msgs[0].FromSession != "" {
		t.Errorf("from = %q, want a system message", msgs[0].FromSession)
	}
	if !strings.HasPrefix(body, "[hopp] Session p status:\n") {
		t.Errorf("body = %q, want the [hopp] headline naming the parent", body)
	}
	if !strings.Contains(body, "- c1: idle 20m\n") || strings.Contains(body, "c2") {
		t.Errorf("body = %q, want only c1's line", body)
	}
	if !strings.HasSuffix(body, "Act autonomously: unblock, restart or replace stalled sessions.") {
		t.Errorf("body = %q, want the closing line", body)
	}
	if strings.Contains(body, "worker") || strings.Contains(body, "PR") {
		t.Errorf("body = %q, want no worker/PR wording", body)
	}
	if len(woke) != 1 || woke[0] != "p" {
		t.Errorf("expected wake(p), got %v", woke)
	}
	if n := len(eventsOfType(t, st, "message.queued")); n != 1 {
		t.Errorf("message.queued events = %d, want 1", n)
	}
	sent := eventsOfType(t, st, "session.children_summary_sent")
	if len(sent) != 1 || sent[0].SessionID != "p" || sent[0].Data["stalled"] != float64(1) {
		t.Errorf("children_summary_sent = %+v, want one for p with stalled=1", sent)
	}
}

func TestNoSummaryWhenNoChildIsStalled(t *testing.T) {
	st := openTestStore(t)
	addSession(t, st, "p", "", "running", "idle", 0)
	addSession(t, st, "fresh", "p", "running", "idle", time.Now().Add(-1*time.Minute).Unix())
	addSession(t, st, "busy", "p", "running", "active", stale())
	addSession(t, st, "nots", "p", "running", "idle", 0) // no activity timestamp yet
	addSession(t, st, "lonely", "", "running", "idle", stale())

	hb := New(st, bus.New(st), testConfig(), unknownActivity, func(string) {})
	tick(t, hb)

	for _, id := range []string{"p", "lonely"} {
		if msgs := messagesTo(t, st, id); len(msgs) != 0 {
			t.Fatalf("messages to %s = %+v, want none", id, msgs)
		}
	}
	if n := len(eventsOfType(t, st, "session.children_summary_sent")); n != 0 {
		t.Errorf("children_summary_sent events = %d, want 0", n)
	}
}

func TestEachStalledStateIsReported(t *testing.T) {
	st := openTestStore(t)
	addSession(t, st, "p", "", "running", "idle", 0)
	addSession(t, st, "c-blocked", "p", "running", "blocked", stale())
	addSession(t, st, "c-waiting", "p", "running", "waiting_input", stale())
	addSession(t, st, "c-spawning", "p", "spawning", "idle", stale())
	// "exited" is an Activity value set when the pane dies; State stays
	// "running" until the reconciler marks the session errored.
	addSession(t, st, "c-exited", "p", "running", "exited", 0)

	hb := New(st, bus.New(st), testConfig(), unknownActivity, func(string) {})
	tick(t, hb)

	msgs := messagesTo(t, st, "p")
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	for _, want := range []string{"- c-blocked: blocked 20m\n", "- c-waiting: waiting_input 20m\n", "- c-spawning: idle 20m\n", "- c-exited: exited\n"} {
		if !strings.Contains(msgs[0].Body, want) {
			t.Errorf("body = %q, lacks %q", msgs[0].Body, want)
		}
	}
}

// TestTerminalChildIsNotReported: a child that is done, killed or errored
// keeps its last activity forever; rocket's rule never reports it.
func TestTerminalChildIsNotReported(t *testing.T) {
	st := openTestStore(t)
	addSession(t, st, "p", "", "running", "idle", 0)
	addSession(t, st, "c-killed", "p", "killed", "exited", 0)
	addSession(t, st, "c-done", "p", "done", "idle", stale())
	addSession(t, st, "c-errored", "p", "errored", "exited", 0)

	hb := New(st, bus.New(st), testConfig(), unknownActivity, func(string) {})
	tick(t, hb)

	if msgs := messagesTo(t, st, "p"); len(msgs) != 0 {
		t.Fatalf("messages = %+v, want none for terminal children", msgs)
	}
}

func TestNoSummaryWhileParentIsActive(t *testing.T) {
	st := openTestStore(t)
	addSession(t, st, "p", "", "running", "active", 0)
	addSession(t, st, "c1", "p", "running", "idle", stale())

	hb := New(st, bus.New(st), testConfig(), fixedActivity(activity.Active), func(string) {})
	tick(t, hb)

	if msgs := messagesTo(t, st, "p"); len(msgs) != 0 {
		t.Fatalf("messages = %+v, want none while the parent is active", msgs)
	}
}

func TestAntiSpam(t *testing.T) {
	st := openTestStore(t)
	addSession(t, st, "p", "", "running", "idle", 0)
	addSession(t, st, "c1", "p", "running", "idle", stale())

	hb := New(st, bus.New(st), testConfig(), unknownActivity, func(string) {})
	now := time.Now()
	hb.nowFunc = func() time.Time { return now }
	tick(t, hb)
	// Second tick shortly after, well within HeartbeatInterval.
	hb.nowFunc = func() time.Time { return now.Add(1 * time.Minute) }
	tick(t, hb)
	if msgs := messagesTo(t, st, "p"); len(msgs) != 1 {
		t.Fatalf("expected 1 message after two ticks within interval, got %d", len(msgs))
	}
	// News within the interval waits until it has passed.
	addSession(t, st, "c2", "p", "running", "idle", stale())
	tick(t, hb)
	if msgs := messagesTo(t, st, "p"); len(msgs) != 1 {
		t.Fatalf("expected the news to wait for the interval, got %d messages", len(msgs))
	}
	hb.nowFunc = func() time.Time { return now.Add(6 * time.Minute) }
	tick(t, hb)
	if msgs := messagesTo(t, st, "p"); len(msgs) != 2 {
		t.Fatalf("expected 2 messages once the interval passed, got %d", len(msgs))
	}
}

func TestGrandchildrenReportToTheirOwnParent(t *testing.T) {
	st := openTestStore(t)
	addSession(t, st, "a", "", "running", "idle", 0)
	addSession(t, st, "b", "a", "running", "active", time.Now().Unix())
	addSession(t, st, "c", "b", "running", "idle", stale())

	hb := New(st, bus.New(st), testConfig(), unknownActivity, func(string) {})
	tick(t, hb)

	if msgs := messagesTo(t, st, "a"); len(msgs) != 0 {
		t.Fatalf("messages to a = %+v, want none (b is not stalled)", msgs)
	}
	msgs := messagesTo(t, st, "b")
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "- c: idle 20m") {
		t.Fatalf("messages to b = %+v, want one naming c", msgs)
	}
}

func TestTerminalParentGetsNothing(t *testing.T) {
	st := openTestStore(t)
	for _, state := range []string{"killed", "done", "errored"} {
		p := "p-" + state
		addSession(t, st, p, "", state, "exited", 0)
		addSession(t, st, "c-"+state, p, "running", "idle", stale())
	}

	hb := New(st, bus.New(st), testConfig(), unknownActivity, func(string) {})
	tick(t, hb)

	for _, state := range []string{"killed", "done", "errored"} {
		if msgs := messagesTo(t, st, "p-"+state); len(msgs) != 0 {
			t.Fatalf("messages to %s parent = %+v, want none", state, msgs)
		}
	}
	if n := len(eventsOfType(t, st, "message.queued")); n != 0 {
		t.Errorf("message.queued events = %d, want 0", n)
	}
}

// While the parent or one of its children waits for the human on an open
// ask, the parent has nothing to unblock: no summary wakes it. Once the ask
// is closed the summary comes again.
func TestNoSummaryWhileTheHumanIsAsked(t *testing.T) {
	for _, asker := range []string{"p", "c1"} {
		t.Run("ask from "+asker, func(t *testing.T) {
			st := openTestStore(t)
			addSession(t, st, "p", "", "running", "idle", 0)
			addSession(t, st, "c1", "p", "running", "idle", stale())
			id, err := st.AddAsk(store.Ask{FromSession: asker, Body: "Accept?", Status: store.AskOpen, CreatedAt: time.Now().Unix()})
			if err != nil {
				t.Fatalf("AddAsk: %v", err)
			}

			hb := New(st, bus.New(st), testConfig(), unknownActivity, func(string) {})
			tick(t, hb)
			if msgs := messagesTo(t, st, "p"); len(msgs) != 0 {
				t.Fatalf("messages = %+v, want none while an ask of %s is open", msgs, asker)
			}

			if _, err := st.AnswerAsk(id, "", "yes", time.Now().Unix()); err != nil {
				t.Fatalf("AnswerAsk: %v", err)
			}
			tick(t, hb)
			if msgs := messagesTo(t, st, "p"); len(msgs) != 1 {
				t.Fatalf("messages = %+v, want one once the ask is answered", msgs)
			}
		})
	}
}

// summaryEnv is an idle parent "p" with one child "c1", idle for two hours.
type summaryEnv struct {
	st *store.Store
	c  *clock
	hb *Heartbeat
}

func newSummaryEnv(t *testing.T) summaryEnv {
	t.Helper()
	st, c := openTestStore(t), newClock()
	addSession(t, st, "p", "", "running", "idle", 0)
	addSession(t, st, "c1", "p", "running", "idle", c.t.Add(-2*time.Hour).Unix())
	return summaryEnv{st: st, c: c, hb: reminderBeat(st, c, unknownActivity, noWake)}
}

func (e summaryEnv) set(t *testing.T, id string, act activity.State, ago time.Duration) {
	t.Helper()
	if err := e.st.UpdateSessionActivity(id, string(act), e.c.t.Add(-ago).Unix()); err != nil {
		t.Fatal(err)
	}
}

// ticks runs n sweeps, each past the interval, and checks how many summaries
// p has been sent so far.
func (e summaryEnv) ticks(t *testing.T, n, want int) {
	t.Helper()
	for range n {
		tick(t, e.hb)
		e.c.advance(testConfig().HeartbeatInterval + time.Second)
	}
	if msgs := messagesTo(t, e.st, "p"); len(msgs) != want {
		t.Fatalf("%d summaries, want %d: %+v", len(msgs), want, msgs)
	}
}

func TestTheSameStallIsSummedUpOnce(t *testing.T) {
	for _, act := range []activity.State{activity.Idle, activity.Blocked, activity.WaitingInput, activity.Exited} {
		t.Run(string(act), func(t *testing.T) {
			e := newSummaryEnv(t)
			e.set(t, "c1", act, 2*time.Hour)
			e.ticks(t, 1, 1)
			if act == activity.Exited {
				// The monitor stamps a dead Claude root anew on every poll.
				for range 5 {
					e.set(t, "c1", act, 0)
					e.ticks(t, 1, 1)
				}
			}
			e.ticks(t, 20, 1)
		})
	}
}

func TestANewStallIsSummedUpWithTheOldOnes(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*testing.T, summaryEnv)
		lines  []string
	}{
		"another child stalls": {func(t *testing.T, e summaryEnv) {
			addSession(t, e.st, "c2", "p", "running", "blocked", e.c.t.Add(-20*time.Minute).Unix())
		}, []string{"- c1: idle", "- c2: blocked"}},
		// Too short for a sweep to see: only the time moved.
		"it worked and stalled again": {func(t *testing.T, e summaryEnv) {
			e.set(t, "c1", activity.Idle, 16*time.Minute)
		}, []string{"- c1: idle"}},
		"idle to exited": {func(t *testing.T, e summaryEnv) {
			e.set(t, "c1", activity.Exited, 0)
		}, []string{"- c1: exited"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSummaryEnv(t)
			e.ticks(t, 3, 1)
			tc.change(t, e)
			e.ticks(t, 5, 2)
			body := lastMessage(t, e.st, "p").Body
			for _, line := range tc.lines {
				if !strings.Contains(body, line) {
					t.Errorf("body = %q, lacks %q", body, line)
				}
			}
		})
	}
}

// A child that was restored and died again between two sweeps is news.
func TestASecondDeathOfARestoredChildIsNews(t *testing.T) {
	e := newSummaryEnv(t)
	e.set(t, "c1", activity.Exited, 0)
	e.ticks(t, 3, 1)
	bus.New(e.st).Publish("session.restored", "c1", nil)
	e.ticks(t, 3, 2)
}

// A harness that reads its old journal shows a restored child idle since before
// the restore. Its stall is a new one all the same.
func TestARestoredChildWithItsOldJournalTimeIsNews(t *testing.T) {
	for _, act := range []activity.State{activity.Idle, activity.Blocked, activity.WaitingInput} {
		for _, seenEmpty := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, seen empty %v", act, seenEmpty), func(t *testing.T) {
				e := newSummaryEnv(t)
				since := e.c.t.Add(-2 * time.Hour).Unix()
				e.set(t, "c1", act, 2*time.Hour)
				e.ticks(t, 3, 1)
				bus.New(e.st).Publish("session.restored", "c1", nil)
				if seenEmpty {
					e.set(t, "c1", "", 0)
					e.ticks(t, 1, 1)
				}
				if err := e.st.UpdateSessionActivity("c1", string(act), since); err != nil {
					t.Fatal(err)
				}
				e.ticks(t, 5, 2)
			})
		}
	}
}

func TestAChildThatLeavesTheListIsNoNewsButItsNextStallIs(t *testing.T) {
	e := newSummaryEnv(t)
	addSession(t, e.st, "c2", "p", "running", "exited", 0)
	e.ticks(t, 2, 1)
	e.set(t, "c2", activity.Active, 0)
	e.ticks(t, 2, 1)
	e.set(t, "c2", activity.Exited, 0)
	e.ticks(t, 2, 2)
}

// While a journal cannot be read the activity is empty. The stall it had is
// still the same one when the journal can be read again.
func TestAnUnreadableJournalDoesNotRepeatTheSummary(t *testing.T) {
	e := newSummaryEnv(t)
	since := e.c.t.Add(-2 * time.Hour).Unix()
	e.ticks(t, 1, 1)
	e.set(t, "c1", "", 0)
	e.ticks(t, 1, 1)
	if err := e.st.UpdateSessionActivity("c1", string(activity.Idle), since); err != nil {
		t.Fatal(err)
	}
	e.ticks(t, 3, 1)
}

func TestASummaryThatDidNotArriveIsSentAgain(t *testing.T) {
	for _, status := range []string{"queued", "delivering", "accepted", "delivered"} {
		t.Run(status, func(t *testing.T) {
			e := newSummaryEnv(t)
			e.ticks(t, 1, 1)
			setStatus(t, e.st, lastMessage(t, e.st, "p").ID, status)
			e.ticks(t, 3, 1)
		})
	}
	t.Run("failed", func(t *testing.T) {
		e := newSummaryEnv(t)
		e.ticks(t, 1, 1)
		setStatus(t, e.st, lastMessage(t, e.st, "p").ID, "failed")
		e.ticks(t, 3, 2)
	})
	t.Run("gone", func(t *testing.T) {
		e := newSummaryEnv(t)
		e.ticks(t, 1, 1)
		if err := e.st.PurgeOld(time.Now().Add(time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		e.ticks(t, 3, 1)
	})
	// Only what the lost summary was first to tell is told again.
	t.Run("the news was over before the failure was seen", func(t *testing.T) {
		e := newSummaryEnv(t)
		e.ticks(t, 1, 1)
		setStatus(t, e.st, lastMessage(t, e.st, "p").ID, "delivered")
		addSession(t, e.st, "c2", "p", "running", "exited", 0)
		e.ticks(t, 1, 2)
		setStatus(t, e.st, lastMessage(t, e.st, "p").ID, "failed")
		e.set(t, "c2", activity.Active, 0)
		e.ticks(t, 3, 2)
	})
}

func TestAHeldBackSummaryIsSentLater(t *testing.T) {
	e := newSummaryEnv(t)
	state := activity.Active
	e.hb.getActivity = func(string) (activity.State, bool) { return state, true }
	e.ticks(t, 3, 0)
	state = activity.Idle
	e.ticks(t, 3, 1)

	id, err := e.st.AddAsk(store.Ask{FromSession: "p", Body: "?", Status: store.AskOpen})
	if err != nil {
		t.Fatal(err)
	}
	e.set(t, "c1", activity.Exited, 0)
	e.ticks(t, 3, 1)
	if _, err := e.st.WithdrawAsk(id, "", e.c.t.Unix()); err != nil {
		t.Fatal(err)
	}
	e.ticks(t, 3, 2)
}

// What was told is dropped with the session it is about.
func TestTheHeartbeatForgetsSessionsThatAreGone(t *testing.T) {
	e := newSummaryEnv(t)
	e.ticks(t, 1, 1)
	if err := e.st.UpdateSessionState("c1", "killed"); err != nil {
		t.Fatal(err)
	}
	e.ticks(t, 1, 1)
	if n := len(e.hb.told["p"]); n != 0 {
		t.Errorf("%d children remembered, want none", n)
	}
	if err := e.st.UpdateSessionState("p", "killed"); err != nil {
		t.Fatal(err)
	}
	e.ticks(t, 1, 1)
	if len(e.hb.told) != 0 || len(e.hb.lastSent) != 0 {
		t.Errorf("told = %v, lastSent = %v, want both empty", e.hb.told, e.hb.lastSent)
	}
}
