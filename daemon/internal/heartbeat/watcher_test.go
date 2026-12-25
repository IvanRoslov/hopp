package heartbeat

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/IvanRoslov/hopp/internal/activity"
	"github.com/IvanRoslov/hopp/internal/bus"
	"github.com/IvanRoslov/hopp/internal/store"
)

const stalledText = "Session orch and its workers have been idle for over an hour. It may be finished or stuck: check it with hopp chat orch, then write to it or close the task."

func endedText(kind string) string {
	return "Session orch ended with an error (" + kind + "). See it with hopp ls --all and hopp task ls; restart it or tell the human."
}

// watchEnv is a session "orch" watched by the live session "head", which is
// not its parent, and a worker "w" of orch with a worker "g" of its own.
// Everyone has been idle for two hours. The clock starts at the real now,
// because the store stamps a notice with the real time.
type watchEnv struct {
	st *store.Store
	c  *clock
	hb *Heartbeat
}

func newWatchEnv(t *testing.T) watchEnv {
	t.Helper()
	return watchEnvOn(t, openTestStore(t))
}

func watchEnvOn(t *testing.T, st *store.Store) watchEnv {
	t.Helper()
	c := &clock{t: time.Now()}
	old := c.t.Add(-2 * time.Hour).Unix()
	addSession(t, st, "head", "", "running", "idle", old)
	addWatched(t, st, "orch", "head", old)
	addSession(t, st, "w", "orch", "running", "idle", old)
	addSession(t, st, "g", "w", "running", "idle", old)
	return watchEnv{st: st, c: c, hb: watchBeat(st, c)}
}

func watchBeat(st *store.Store, c *clock) *Heartbeat {
	hb := New(st, bus.New(st), testConfig(), unknownActivity, noWake)
	hb.nowFunc = c.now
	return hb
}

func addWatched(t *testing.T, st *store.Store, id, watcher string, ts int64) {
	t.Helper()
	if err := st.AddSession(store.Session{ID: id, Agent: "claude-code", WorktreePath: "/wt/" + id, TmuxName: id,
		State: "running", Activity: "idle", ActivityTS: ts, CreatedAt: ts, Watcher: watcher}); err != nil {
		t.Fatalf("AddSession(%s): %v", id, err)
	}
}

func (e watchEnv) set(t *testing.T, id string, state string, act activity.State, ago time.Duration) {
	t.Helper()
	if err := e.st.UpdateSessionState(id, state); err != nil {
		t.Fatalf("UpdateSessionState: %v", err)
	}
	if err := e.st.UpdateSessionActivity(id, string(act), e.c.t.Add(-ago).Unix()); err != nil {
		t.Fatalf("UpdateSessionActivity: %v", err)
	}
}

// ticks runs n ticks, an interval apart.
func (e watchEnv) ticks(t *testing.T, n int) {
	t.Helper()
	for range n {
		tick(t, e.hb)
		e.c.advance(testConfig().HeartbeatInterval)
	}
}

// wantNotices checks the bodies of the notices written so far, in order.
func wantNotices(t *testing.T, st *store.Store, want ...string) {
	t.Helper()
	rs, err := st.ListReminders("", true)
	if err != nil {
		t.Fatalf("ListReminders: %v", err)
	}
	var got []string
	for _, r := range rs {
		if r.Source != store.ReminderWatch {
			t.Errorf("reminder %+v, want only watch notices", r)
		}
		got = append(got, r.Body)
	}
	if len(got) != len(want) {
		t.Fatalf("notices = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("notice %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestWatcherHearsOfEachKindOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		state string
		act   activity.State
		want  string
	}{
		"errored":       {"errored", activity.Idle, endedText("errored")},
		"exited":        {"running", activity.Exited, endedText("exited")},
		"idle":          {"running", activity.Idle, stalledText},
		"blocked":       {"running", activity.Blocked, stalledText},
		"waiting_input": {"running", activity.WaitingInput, stalledText},
	} {
		t.Run(name, func(t *testing.T) {
			e := newWatchEnv(t)
			e.set(t, "orch", tc.state, tc.act, 2*time.Hour)
			e.ticks(t, 3)
			wantNotices(t, e.st, tc.want)
			rs, _ := e.st.ListReminders("head", true)
			if len(rs) != 1 {
				t.Errorf("notices to head = %+v, want the one", rs)
			}
		})
	}
}

func TestWatcherIsNotToldOfASessionThatIsFineOrClosed(t *testing.T) {
	for name, change := range map[string]func(*testing.T, watchEnv){
		"killed": func(t *testing.T, e watchEnv) { e.set(t, "orch", "killed", activity.Idle, 2*time.Hour) },
		"done":   func(t *testing.T, e watchEnv) { e.set(t, "orch", "done", activity.Exited, 2*time.Hour) },
		"active": func(t *testing.T, e watchEnv) { e.set(t, "orch", "running", activity.Active, 2*time.Hour) },
		"active grandchild": func(t *testing.T, e watchEnv) {
			e.set(t, "g", "running", activity.Active, 2*time.Hour)
		},
		"grandchild asks the human": func(t *testing.T, e watchEnv) {
			if _, err := e.st.AddAsk(store.Ask{FromSession: "g", Body: "?", Status: store.AskOpen}); err != nil {
				t.Fatal(err)
			}
		},
		"it asks the human": func(t *testing.T, e watchEnv) {
			if _, err := e.st.AddAsk(store.Ask{FromSession: "orch", Body: "?", Status: store.AskOpen}); err != nil {
				t.Fatal(err)
			}
		},
		"idle for less than an hour": func(t *testing.T, e watchEnv) {
			e.set(t, "orch", "running", activity.Idle, 40*time.Minute)
		},
		"worker ended 5 minutes ago": func(t *testing.T, e watchEnv) {
			e.set(t, "g", "done", activity.Idle, 5*time.Minute)
		},
		"nobody watches": func(t *testing.T, e watchEnv) {
			s, err := e.st.GetSession("orch")
			if err != nil {
				t.Fatal(err)
			}
			s.Watcher = ""
			if err := e.st.UpdateSession(s); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newWatchEnv(t)
			change(t, e)
			e.ticks(t, 3)
			wantNotices(t, e.st)
		})
	}
}

// An ended session keeps its last activity for good: one killed at work must
// not hide a stall for ever.
func TestAnEndedWorkerThatWasActiveDoesNotHideAStall(t *testing.T) {
	e := newWatchEnv(t)
	e.set(t, "g", "killed", activity.Active, 2*time.Hour)
	e.ticks(t, 1)
	wantNotices(t, e.st, stalledText)
}

func TestWatcherHearsAgainAfterTheSessionWorked(t *testing.T) {
	e := newWatchEnv(t)
	e.ticks(t, 2)
	wantNotices(t, e.st, stalledText)

	e.set(t, "orch", "running", activity.Active, 0)
	e.ticks(t, 1)
	e.set(t, "orch", "running", activity.Idle, 0)
	e.ticks(t, 1)
	wantNotices(t, e.st, stalledText)

	e.c.advance(watcherStall)
	e.ticks(t, 3)
	wantNotices(t, e.st, stalledText, stalledText)
}

func TestWatcherHearsAgainWhenARestartedSessionDies(t *testing.T) {
	for name, act := range map[string]activity.State{"errored": activity.Idle, "exited": activity.Exited} {
		t.Run(name, func(t *testing.T) {
			e := newWatchEnv(t)
			state := map[string]string{"errored": "errored", "exited": "running"}[name]
			e.set(t, "orch", state, act, 0)
			e.ticks(t, 2)
			wantNotices(t, e.st, endedText(name))

			e.set(t, "orch", "running", activity.Ready, 0)
			e.ticks(t, 2)
			e.set(t, "orch", state, act, 0)
			e.ticks(t, 2)
			wantNotices(t, e.st, endedText(name), endedText(name))
		})
	}
}

// The reconciler turns a dead pane into errored later: the same death.
func TestADeathIsReportedOnceAsItIsPromotedToErrored(t *testing.T) {
	e := newWatchEnv(t)
	e.set(t, "orch", "running", activity.Exited, 0)
	e.ticks(t, 1)
	e.set(t, "orch", "errored", activity.Exited, 0)
	e.ticks(t, 2)
	wantNotices(t, e.st, endedText("exited"))
}

func TestARestartDoesNotRepeatAWatchNotice(t *testing.T) {
	e := newWatchEnv(t)
	e.ticks(t, 1)
	e.hb = watchBeat(e.st, e.c)
	e.ticks(t, 2)
	wantNotices(t, e.st, stalledText)
}

func TestWatchNoticeReachesALiveWatcher(t *testing.T) {
	e := newWatchEnv(t)
	tick(t, e.hb)
	e.c.advance(time.Second)
	tickReminders(t, e.hb)
	if m := onlyMessage(t, e.st, "head"); m.Body != "[hopp] "+stalledText || m.FromSession != "" {
		t.Errorf("message = %+v, want the notice from the daemon", m)
	}
}

func TestWatchNoticeGoesToTheMailboxOfAWatcherThatIsOff(t *testing.T) {
	e := newWatchEnv(t)
	e.set(t, "head", "killed", activity.Idle, 0)
	if err := e.st.AddMailbox("head"); err != nil {
		t.Fatal(err)
	}
	tick(t, e.hb)
	e.c.advance(time.Second)
	tickReminders(t, e.hb)
	if mail := mailOf(t, e.st, "head"); len(mail) != 1 || mail[0].Body != "[hopp] "+stalledText {
		t.Errorf("mail = %+v, want the notice", mail)
	}
}

// With nobody to tell, the stall stays unreported, so that a watcher of that
// name hears of it once it exists.
func TestAWatcherThatIsGoneIsSkippedUntilItExists(t *testing.T) {
	e := newWatchEnv(t)
	if err := e.st.RemoveSessions([]string{"head"}); err != nil {
		t.Fatal(err)
	}
	e.ticks(t, 2)
	wantNotices(t, e.st)
	if err := e.st.AddMailbox("head"); err != nil {
		t.Fatal(err)
	}
	e.ticks(t, 2)
	wantNotices(t, e.st, stalledText)
}

func TestNeverActiveSessionStallsFromItsCreation(t *testing.T) {
	st := openTestStore(t)
	c := &clock{t: time.Now()}
	addSession(t, st, "head", "", "running", "idle", 0)
	if err := st.AddSession(store.Session{ID: "orch", WorktreePath: "/wt", TmuxName: "orch", State: "running",
		Activity: "idle", CreatedAt: c.t.Unix(), Watcher: "head"}); err != nil {
		t.Fatal(err)
	}
	e := watchEnv{st: st, c: c, hb: watchBeat(st, c)}
	e.ticks(t, 1)
	wantNotices(t, st)
	c.advance(watcherStall)
	e.ticks(t, 1)
	wantNotices(t, st, stalledText)
}

func TestACycleOfParentsDoesNotHangTheWatcherSweep(t *testing.T) {
	e := newWatchEnv(t)
	s, err := e.st.GetSession("orch")
	if err != nil {
		t.Fatal(err)
	}
	s.ParentID = "g"
	if err := e.st.UpdateSession(s); err != nil {
		t.Fatal(err)
	}
	e.ticks(t, 1)
	wantNotices(t, e.st, stalledText)
}

func TestOneFailedWatchReportDoesNotStopTheOthers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hopp.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	c := &clock{t: time.Now()}
	// The bad one is older, so the sweep meets it first.
	addWatched(t, st, "bad", "badhead", c.t.Add(-3*time.Hour).Unix())
	addSession(t, st, "badhead", "", "running", "idle", 0)
	e := watchEnvOn(t, st)

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER refuse_bad BEFORE INSERT ON reminders
		WHEN NEW.to_session = 'badhead' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	e.ticks(t, 1)
	wantNotices(t, st, stalledText)
}

// A burst of work too short for any sweep to see it still ends the episode,
// whoever in the tree did it.
func TestWorkBetweenTwoSweepsStartsANewEpisode(t *testing.T) {
	for _, who := range []string{"orch", "g"} {
		t.Run(who, func(t *testing.T) {
			e := newWatchEnv(t)
			e.ticks(t, 1)
			// It worked for two minutes and has been idle again for one.
			e.set(t, who, "running", activity.Idle, time.Minute)
			e.ticks(t, 11)
			wantNotices(t, e.st, stalledText)
			e.ticks(t, 4)
			wantNotices(t, e.st, stalledText, stalledText)
		})
	}
}

func TestAnAskAfterANoticeDoesNotStartANewEpisode(t *testing.T) {
	e := newWatchEnv(t)
	e.ticks(t, 1)
	id, err := e.st.AddAsk(store.Ask{FromSession: "g", Body: "?", Status: store.AskOpen})
	if err != nil {
		t.Fatal(err)
	}
	e.ticks(t, 2)
	if _, err := e.st.WithdrawAsk(id, "", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	e.ticks(t, 15)
	wantNotices(t, e.st, stalledText)
}

func TestADeathAfterAStallIsReportedOnceMore(t *testing.T) {
	for name, tc := range map[string]struct {
		state string
		act   activity.State
	}{"errored": {"errored", activity.Idle}, "exited": {"running", activity.Exited}} {
		t.Run(name, func(t *testing.T) {
			e := newWatchEnv(t)
			e.ticks(t, 2)
			// The death itself is fresh, and must not pass for work.
			e.set(t, "orch", tc.state, tc.act, 0)
			e.ticks(t, 3)
			wantNotices(t, e.st, stalledText, endedText(name))
		})
	}
}

// A launch that never reported any activity: nothing says it works.
func TestALaunchThatNeverBoundStallsFromItsCreation(t *testing.T) {
	st := openTestStore(t)
	c := &clock{t: time.Now()}
	addSession(t, st, "head", "", "running", "idle", 0)
	if err := st.AddSession(store.Session{ID: "orch", WorktreePath: "/wt", TmuxName: "orch", State: "running",
		CreatedAt: c.t.Unix(), Watcher: "head"}); err != nil {
		t.Fatal(err)
	}
	e := watchEnv{st: st, c: c, hb: watchBeat(st, c)}
	e.ticks(t, 12)
	wantNotices(t, st)
	e.ticks(t, 4)
	wantNotices(t, st, stalledText)
}

// The monitor reads a restored session's activity from its old journal, with
// the old time. The hour counts from the restore all the same.
func TestARestoredSessionStallsAnHourAfterTheRestore(t *testing.T) {
	for name, act := range map[string]activity.State{"old journal": activity.Idle, "not polled yet": ""} {
		t.Run(name, func(t *testing.T) {
			e := newWatchEnv(t)
			var ts int64
			if act != "" {
				ts = e.c.t.Add(-2 * time.Hour).Unix()
			}
			if err := e.st.UpdateSessionActivity("orch", string(act), ts); err != nil {
				t.Fatal(err)
			}
			bus.New(e.st).Publish("session.restored", "orch", nil)
			e.ticks(t, 12)
			wantNotices(t, e.st)
			e.ticks(t, 4)
			wantNotices(t, e.st, stalledText)
		})
	}
}

// The monitor stamps a session whose journal it cannot read with the current
// time on every poll. That is not work, whoever in the tree it is.
func TestAnUnreadableJournalDoesNotEndAStall(t *testing.T) {
	for _, who := range []string{"orch", "g"} {
		t.Run(who, func(t *testing.T) {
			e := newWatchEnv(t)
			before, err := e.st.GetSession(who)
			if err != nil {
				t.Fatal(err)
			}
			e.ticks(t, 1)
			for range 3 {
				e.set(t, who, "running", "", 0)
				e.ticks(t, 1)
			}
			if err := e.st.UpdateSessionActivity(who, before.Activity, before.ActivityTS); err != nil {
				t.Fatal(err)
			}
			e.ticks(t, 14)
			wantNotices(t, e.st, stalledText)
		})
	}
}

// An orchestrator that answers each summary with a short turn: while the
// summary repeated itself, the answers kept the tree fresh for ever.
func TestAnOrchestratorThatAnswersItsSummaryStillStalls(t *testing.T) {
	st := openTestStore(t)
	c := &clock{t: time.Now()}
	addSession(t, st, "head", "", "running", "idle", c.t.Unix())
	addWatched(t, st, "orch", "head", c.t.Unix())
	addSession(t, st, "w", "orch", "running", "idle", c.t.Unix())
	e := watchEnv{st: st, c: c, hb: watchBeat(st, c)}

	answered := 0
	for range 4 * 60 / 5 {
		e.ticks(t, 1)
		msgs := messagesTo(t, st, "orch")
		if len(msgs) > answered {
			answered = len(msgs)
			setStatus(t, st, lastMessage(t, st, "orch").ID, "delivered")
			e.set(t, "orch", "running", activity.Idle, 0)
		}
	}
	if answered != 1 {
		t.Errorf("%d summaries in four hours, want 1", answered)
	}
	wantNotices(t, st, stalledText)
}
