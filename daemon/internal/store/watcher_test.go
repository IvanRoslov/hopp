package store

import "testing"

func watchOf(t *testing.T, s *Store, id string) (watcher, reported string) {
	t.Helper()
	sess, err := s.GetSession(id)
	if err != nil {
		t.Fatalf("GetSession %s: %v", id, err)
	}
	return sess.Watcher, sess.WatchReported
}

func TestSessionWatcherRoundTrip(t *testing.T) {
	s := openTestStore(t)
	mustAddSession(t, s, "plain")
	if w, r := watchOf(t, s, "plain"); w != "" || r != "" {
		t.Errorf("defaults = %q %q, want none", w, r)
	}
	if err := s.AddSession(Session{ID: "a", WorktreePath: "/w", TmuxName: "a", State: "running", Watcher: "head"}); err != nil {
		t.Fatal(err)
	}
	if w, _ := watchOf(t, s, "a"); w != "head" {
		t.Errorf("watcher = %q, want head", w)
	}
}

// A session is written back whole from a copy read earlier, which must not
// undo a report made in between.
func TestUpdateSessionKeepsWatchReported(t *testing.T) {
	s := openTestStore(t)
	if err := s.AddSession(Session{ID: "a", WorktreePath: "/w", TmuxName: "a", State: "running", Watcher: "head"}); err != nil {
		t.Fatal(err)
	}
	old, err := s.GetSession("a")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReportToWatcher("a", "stalled", "x"); err != nil {
		t.Fatal(err)
	}
	old.Watcher = "other"
	if err := s.UpdateSession(old); err != nil {
		t.Fatal(err)
	}
	if w, r := watchOf(t, s, "a"); w != "other" || r != "stalled" {
		t.Errorf("after update = %q %q, want other stalled", w, r)
	}
}

func TestReportToWatcher(t *testing.T) {
	s := openTestStore(t)
	mustAddSession(t, s, "plain")
	if err := s.AddSession(Session{ID: "a", WorktreePath: "/w", TmuxName: "a", State: "running", Watcher: "head"}); err != nil {
		t.Fatal(err)
	}
	for _, r := range [][3]string{{"a", "stalled", "first"}, {"a", "stalled", "second"}, {"plain", "stalled", "nobody watches"}} {
		if err := s.ReportToWatcher(r[0], r[1], r[2]); err != nil {
			t.Fatalf("ReportToWatcher %v: %v", r, err)
		}
	}
	rs, err := s.ListReminders("", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 {
		t.Fatalf("reminders = %+v, want only the first report", rs)
	}
	r := rs[0]
	if r.To != "head" || r.Body != "first" || r.Source != ReminderWatch || r.Status != ReminderPending || r.DueAt == 0 || r.DueAt != r.CreatedAt {
		t.Errorf("reminder = %+v, want a pending watch notice for head, due at once", r)
	}
	if _, got := watchOf(t, s, "a"); got != "stalled" {
		t.Errorf("reported = %q, want stalled", got)
	}

	if err := s.ClearWatchReport("a"); err != nil {
		t.Fatal(err)
	}
	if _, got := watchOf(t, s, "a"); got != "" {
		t.Errorf("reported after clear = %q", got)
	}
	if err := s.ReportToWatcher("a", "errored", "again"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM reminders`); n != 2 {
		t.Errorf("reminders = %d, want a second one after the clear", n)
	}
}

// A death is news after a stall; nothing is news after a death.
func TestReportToWatcherAfterAnEarlierReport(t *testing.T) {
	for _, tc := range []struct {
		first, second string
		want          string
		notices       int
	}{
		{"stalled", "stalled", "stalled", 1},
		{"stalled", "errored", "errored", 2},
		{"stalled", "exited", "exited", 2},
		{"exited", "errored", "exited", 1},
		{"errored", "exited", "errored", 1},
		{"errored", "stalled", "errored", 1},
		{"exited", "stalled", "exited", 1},
	} {
		t.Run(tc.first+" then "+tc.second, func(t *testing.T) {
			s := openTestStore(t)
			if err := s.AddSession(Session{ID: "a", WorktreePath: "/w", TmuxName: "a", State: "running", Watcher: "head"}); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{tc.first, tc.second} {
				if err := s.ReportToWatcher("a", kind, kind); err != nil {
					t.Fatal(err)
				}
			}
			if _, got := watchOf(t, s, "a"); got != tc.want {
				t.Errorf("reported = %q, want %q", got, tc.want)
			}
			if n := count(t, s, `SELECT count(*) FROM reminders`); n != tc.notices {
				t.Errorf("notices = %d, want %d", n, tc.notices)
			}
		})
	}
}

func TestReportToWatcherIsAllOrNothing(t *testing.T) {
	s := openTestStore(t)
	if err := s.AddSession(Session{ID: "a", WorktreePath: "/w", TmuxName: "a", State: "running", Watcher: "head"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON reminders BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.ReportToWatcher("a", "stalled", "x"); err == nil {
		t.Fatal("ReportToWatcher succeeded without its reminder")
	}
	if _, got := watchOf(t, s, "a"); got != "" {
		t.Errorf("reported = %q though the notice was not stored", got)
	}
}

func TestMoveRemindersMovesTheWatcherToo(t *testing.T) {
	s := openTestStore(t)
	for id, watcher := range map[string]string{"a": "old", "b": "other", "c": ""} {
		if err := s.AddSession(Session{ID: id, WorktreePath: "/w", TmuxName: id, State: "running", Watcher: watcher}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ReportToWatcher("a", WatchStalled, "x"); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveReminders("old", "new"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"a": "new", "b": "other", "c": ""} {
		if got, _ := watchOf(t, s, id); got != want {
			t.Errorf("watcher of %s = %q, want %q", id, got, want)
		}
	}
	if _, got := watchOf(t, s, "a"); got != WatchStalled {
		t.Errorf("reported = %q, want the report kept", got)
	}
}

func TestMoveRemindersIsAllOrNothing(t *testing.T) {
	s := openTestStore(t)
	if err := s.AddSession(Session{ID: "a", WorktreePath: "/w", TmuxName: "a", State: "running", Watcher: "old"}); err != nil {
		t.Fatal(err)
	}
	id := mustAddReminder(t, s, Reminder{To: "old", Body: "x", DueAt: 1})
	if _, err := s.db.Exec(`CREATE TRIGGER refuse BEFORE UPDATE OF watcher ON sessions BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveReminders("old", "new"); err == nil {
		t.Fatal("MoveReminders succeeded without moving the watcher")
	}
	if r := mustReminder(t, s, id); r.To != "old" {
		t.Errorf("reminder moved to %q though the watcher did not", r.To)
	}
}
