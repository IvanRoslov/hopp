package session

import (
	"context"
	"testing"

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

func TestRestoreKeepsTheWatcher(t *testing.T) {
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
	if got.Watcher != "head" || got.WatchReported != "errored" {
		t.Errorf("after restore = %q %q, want head errored", got.Watcher, got.WatchReported)
	}
}
