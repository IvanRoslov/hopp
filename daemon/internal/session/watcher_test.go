package session

import (
	"context"
	"testing"
	"time"

	"github.com/IvanRoslov/hopp/internal/activity"
	"github.com/IvanRoslov/hopp/internal/heartbeat"
	"github.com/IvanRoslov/hopp/internal/store"
)

func spawnWatched(t *testing.T, e testEnv, req SpawnReq) store.Session {
	t.Helper()
	req.Profile = fakeProfile()
	if req.Dir == "" {
		req.Dir = t.TempDir()
	}
	sess, err := e.m.Spawn(context.Background(), req)
	if err != nil {
		t.Fatalf("Spawn %s: %v", req.ID, err)
	}
	return sess
}

func TestSpawnStoresTheWatcherAndChildrenDoNotInheritIt(t *testing.T) {
	e := testManager(t)
	spawnWatched(t, e, SpawnReq{ID: "head"})
	if got := spawnWatched(t, e, SpawnReq{ID: "orch", Watcher: "head"}).Watcher; got != "head" {
		t.Errorf("watcher = %q, want head", got)
	}
	if got := spawnWatched(t, e, SpawnReq{ID: "worker", ParentID: "orch", CallerID: "orch"}).Watcher; got != "" {
		t.Errorf("child's watcher = %q, want none", got)
	}
}

func TestSpawnWatcherMayBeAMailboxOrAnEndedSession(t *testing.T) {
	e := testManager(t)
	if err := e.st.AddMailbox("cto"); err != nil {
		t.Fatal(err)
	}
	if got := spawnWatched(t, e, SpawnReq{ID: "a", Watcher: "cto"}).Watcher; got != "cto" {
		t.Errorf("watcher = %q, want cto", got)
	}
	if err := e.st.UpdateSessionState("a", "killed"); err != nil {
		t.Fatal(err)
	}
	if got := spawnWatched(t, e, SpawnReq{ID: "b", Watcher: "a"}).Watcher; got != "a" {
		t.Errorf("watcher = %q, want a", got)
	}
}

func TestSpawnUnknownWatcherRefused(t *testing.T) {
	e := testManager(t)
	_, err := e.m.Spawn(context.Background(), SpawnReq{ID: "a", Dir: t.TempDir(), Profile: fakeProfile(), Watcher: "ghost"})
	if validationCode(err) != "watcher_unknown" {
		t.Fatalf("err = %v, want watcher_unknown", err)
	}
	if len(e.rt.Created) != 0 {
		t.Errorf("a session was launched")
	}
}

// The restored session starts a new episode: if it dies again before the next
// sweep, its watcher must hear of it.
func TestRestoreKeepsTheWatcherAndClearsTheReport(t *testing.T) {
	e := testManager(t)
	spawnWatched(t, e, SpawnReq{ID: "head"})
	spawnWatched(t, e, SpawnReq{ID: "orch", Watcher: "head"})
	if err := e.st.ReportToWatcher("orch", "errored", "x"); err != nil {
		t.Fatal(err)
	}
	e.rt.Die("orch")
	if err := e.m.Restore(context.Background(), "orch", RestoreOpts{}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	got, err := e.st.GetSession("orch")
	if err != nil {
		t.Fatal(err)
	}
	if got.Watcher != "head" || got.WatchReported != "" {
		t.Errorf("after restore = %q %q, want head and no report", got.Watcher, got.WatchReported)
	}
}

func TestASessionThatDiesAgainAfterARestoreIsReportedAgain(t *testing.T) {
	e := testManager(t)
	e.cfg.HeartbeatInterval = time.Minute
	spawnWatched(t, e, SpawnReq{ID: "head"})
	spawnWatched(t, e, SpawnReq{ID: "orch", Watcher: "head"})
	hb := heartbeat.New(e.st, nil, e.cfg, func(string) (activity.State, bool) { return "", false }, nil)

	for i := range 2 {
		if i > 0 {
			// No sweep sees it live.
			if err := e.m.Restore(context.Background(), "orch", RestoreOpts{}); err != nil {
				t.Fatalf("Restore: %v", err)
			}
		}
		e.rt.Die("orch")
		if err := e.st.UpdateSessionState("orch", "errored"); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := hb.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		rs, err := e.st.ListReminders("head", true)
		if err != nil {
			t.Fatal(err)
		}
		if len(rs) != i+1 {
			t.Fatalf("notices after death %d = %+v, want %d", i+1, rs, i+1)
		}
	}
}

// The activity stored before the restore belongs to the agent that is gone.
// Whatever it says, and however old the session is, the sweep right after a
// restore, before the monitor has looked, finds nothing to report.
func TestNothingIsReportedRightAfterARestore(t *testing.T) {
	for _, tc := range []struct{ state, activity string }{
		{"errored", "exited"}, {"killed", "exited"}, {"errored", "idle"}, {"killed", "active"}, {"errored", ""},
	} {
		t.Run(tc.state+" "+tc.activity, func(t *testing.T) {
			e := testManager(t)
			e.cfg.HeartbeatInterval = time.Minute
			spawnWatched(t, e, SpawnReq{ID: "head"})
			long := time.Now().Add(-3 * time.Hour).Unix()
			if err := e.st.AddSession(store.Session{ID: "orch", WorktreePath: t.TempDir(), TmuxName: "orch", Agent: "fake",
				State: tc.state, Activity: tc.activity, ActivityTS: long, CreatedAt: long, Watcher: "head"}); err != nil {
				t.Fatal(err)
			}
			if err := e.m.Restore(context.Background(), "orch", RestoreOpts{}); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			if got, err := e.st.GetSession("orch"); err != nil || got.Activity != "" || got.ActivityTS != 0 {
				t.Errorf("activity after restore = %q at %d (%v), want none", got.Activity, got.ActivityTS, err)
			}
			hb := heartbeat.New(e.st, nil, e.cfg, func(string) (activity.State, bool) { return "", false }, nil)
			for range 2 {
				if err := hb.Tick(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if rs, err := e.st.ListReminders("head", true); err != nil || len(rs) != 0 {
				t.Errorf("notices = %+v (%v), want none", rs, err)
			}
		})
	}
}
