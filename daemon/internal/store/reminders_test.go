package store

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func mustAddReminder(t *testing.T, s *Store, r Reminder) int64 {
	t.Helper()
	id, err := s.AddReminder(r)
	if err != nil {
		t.Fatalf("AddReminder: %v", err)
	}
	return id
}

func mustReminder(t *testing.T, s *Store, id int64) Reminder {
	t.Helper()
	r, err := s.GetReminder(id)
	if err != nil {
		t.Fatalf("GetReminder %d: %v", id, err)
	}
	return r
}

func reminderIDs(t *testing.T) func([]Reminder, error) []int64 {
	return func(rs []Reminder, err error) []int64 {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		ids := []int64{}
		for _, r := range rs {
			ids = append(ids, r.ID)
		}
		return ids
	}
}

func TestReminderRoundTrip(t *testing.T) {
	s := openTestStore(t)
	in := Reminder{To: "head", From: "w1", Body: "check \"it\"\nnow", Every: "mon 10:00", DueAt: 100}
	id := mustAddReminder(t, s, in)

	got := mustReminder(t, s, id)
	if got.CreatedAt == 0 {
		t.Errorf("CreatedAt not set")
	}
	want := in
	want.ID, want.Source, want.Status, want.CreatedAt = id, ReminderSet, ReminderPending, got.CreatedAt
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if _, err := s.GetReminder(id + 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown reminder: %v", err)
	}
}

func TestReminderText(t *testing.T) {
	at := time.Date(2026, 12, 25, 9, 5, 0, 0, time.Local).Unix()
	const mark = "You may have received this already: check whether it is done before you act. "
	for _, tc := range []struct{ from, source, want string }{
		{"head", ReminderSet, "Reminder #7, set by you on 2026-12-25 09:05: ship it"},
		{"w1", ReminderSet, "Reminder #7, set by w1 on 2026-12-25 09:05: ship it"},
		{"", ReminderSet, "Reminder #7, set from a terminal on 2026-12-25 09:05: ship it"},
		{"", ReminderWatch, "ship it"},
	} {
		r := Reminder{ID: 7, To: "head", From: tc.from, Source: tc.source, Body: "ship it", CreatedAt: at}
		if got, want := r.Text(), "[hopp] "+tc.want; got != want {
			t.Errorf("Text = %q, want %q", got, want)
		}
		r.MaybeReceived = true
		if got, want := r.Text(), "[hopp] "+mark+tc.want; got != want {
			t.Errorf("marked Text = %q, want %q", got, want)
		}
	}
}

func TestAddReminderLimit(t *testing.T) {
	s := openTestStore(t)
	// Watch notices are not counted against the limit.
	mustAddReminder(t, s, Reminder{To: "head", Body: "w", Source: ReminderWatch, DueAt: 1})
	var first int64
	for i := 0; i < MaxPendingReminders; i++ {
		id := mustAddReminder(t, s, Reminder{To: "head", Body: "x", DueAt: 1})
		if first == 0 {
			first = id
		}
	}
	if _, err := s.AddReminder(Reminder{To: "head", Body: "one more", DueAt: 1}); !errors.Is(err, ErrTooManyReminders) {
		t.Fatalf("51st: %v, want ErrTooManyReminders", err)
	}
	if n := count(t, s, `SELECT count(*) FROM reminders WHERE body = 'one more'`); n != 0 {
		t.Errorf("the refused reminder was stored")
	}
	mustAddReminder(t, s, Reminder{To: "head", Body: "w", Source: ReminderWatch, DueAt: 1})
	mustAddReminder(t, s, Reminder{To: "other", Body: "x", DueAt: 1})
	// Only pending ones count.
	if err := s.CancelReminder(first); err != nil {
		t.Fatal(err)
	}
	mustAddReminder(t, s, Reminder{To: "head", Body: "x", DueAt: 1})
}

func TestListAndDueReminders(t *testing.T) {
	s := openTestStore(t)
	late := mustAddReminder(t, s, Reminder{To: "a", Body: "late", DueAt: 30})
	early := mustAddReminder(t, s, Reminder{To: "b", Body: "early", DueAt: 10})
	sent := mustAddReminder(t, s, Reminder{To: "a", Body: "sent", DueAt: 10})
	gone := mustAddReminder(t, s, Reminder{To: "a", Body: "gone", DueAt: 5})
	if _, ok, err := s.SendReminder(sent, "a"); !ok || err != nil {
		t.Fatalf("SendReminder: %v %v", ok, err)
	}
	if err := s.CancelReminder(gone); err != nil {
		t.Fatal(err)
	}

	ids := reminderIDs(t)
	for name, c := range map[string]struct{ got, want []int64 }{
		"open, everyone": {ids(s.ListReminders("", false)), []int64{early, sent, late}},
		"open, a":        {ids(s.ListReminders("a", false)), []int64{sent, late}},
		"all, a":         {ids(s.ListReminders("a", true)), []int64{gone, sent, late}},
		"due at 9":       {ids(s.DueReminders(9)), []int64{}},
		"due at 10":      {ids(s.DueReminders(10)), []int64{early}},
		"due at 30":      {ids(s.DueReminders(30)), []int64{early, late}},
		"sent":           {ids(s.SentReminders()), []int64{sent}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s: %v, want %v", name, c.got, c.want)
		}
	}
}

func TestSendReminderMakesOneMessage(t *testing.T) {
	s := openTestStore(t)
	id := mustAddReminder(t, s, Reminder{To: "head", From: "w1", Body: "do it", DueAt: 1})

	msgID, ok, err := s.SendReminder(id, "head")
	if !ok || err != nil {
		t.Fatalf("SendReminder: %v %v", ok, err)
	}
	if _, ok, err := s.SendReminder(id, "head"); ok || err != nil {
		t.Fatalf("second SendReminder: %v %v, want no-op", ok, err)
	}
	if n := count(t, s, `SELECT count(*) FROM messages`); n != 1 {
		t.Fatalf("messages = %d, want 1", n)
	}
	r := mustReminder(t, s, id)
	if r.Status != ReminderSent || r.MessageID != msgID {
		t.Errorf("reminder = %+v, want sent with message %d", r, msgID)
	}
	m, err := s.GetMessage(msgID)
	if err != nil {
		t.Fatal(err)
	}
	if m.ToSession != "head" || m.FromSession != "" || m.Status != "queued" || m.Body != r.Text() || m.CreatedAt == 0 {
		t.Errorf("message = %+v", m)
	}
}

func TestMailReminder(t *testing.T) {
	s := openStoreWithAgent(t)
	once := mustAddReminder(t, s, Reminder{To: "sre", From: "w1", Body: "once", DueAt: 1})
	repeat := mustAddReminder(t, s, Reminder{To: "sre", Body: "repeat", Every: "day 09:00", DueAt: 1})

	// The repeat has failed before: the next occurrence starts afresh.
	if _, _, err := s.SendReminder(repeat, "sre"); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryReminder(repeat, 1, false); err != nil {
		t.Fatal(err)
	}
	for id, next := range map[int64]int64{once: 0, repeat: 500} {
		if ok, err := s.MailReminder(id, "sre", next); !ok || err != nil {
			t.Fatalf("MailReminder %d: %v %v", id, ok, err)
		}
	}
	if ok, err := s.MailReminder(once, "sre", 0); ok || err != nil {
		t.Fatalf("second MailReminder: %v %v, want no-op", ok, err)
	}
	if r := mustReminder(t, s, repeat); r.Attempts != 0 {
		t.Errorf("repeat attempts = %d, want 0", r.Attempts)
	}
	msgs, err := s.ListInboxMessages("sre", InboxUnread, 0)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("mail = %d %v, want 2", len(msgs), err)
	}
	for _, m := range msgs {
		if m.From != "" || !strings.HasPrefix(m.Body, "[hopp] Reminder #") {
			t.Errorf("mail = %+v", m)
		}
	}
	if r := mustReminder(t, s, once); r.Status != ReminderDone {
		t.Errorf("once = %+v, want done", r)
	}
	if r := mustReminder(t, s, repeat); r.Status != ReminderPending || r.DueAt != 500 {
		t.Errorf("repeat = %+v, want pending at 500", r)
	}
}

// Without the mailbox nothing is written, so the reminder must stay pending.
func TestMailReminderWithoutMailboxKeepsIt(t *testing.T) {
	s := openTestStore(t)
	id := mustAddReminder(t, s, Reminder{To: "ghost", Body: "x", DueAt: 1})
	if ok, err := s.MailReminder(id, "ghost", 0); ok || err == nil {
		t.Fatalf("MailReminder: %v %v, want an error", ok, err)
	}
	if r := mustReminder(t, s, id); r.Status != ReminderPending {
		t.Errorf("reminder = %+v, want still pending", r)
	}
}

func TestFinishAndRetryReminder(t *testing.T) {
	s := openTestStore(t)
	send := func(id int64) {
		t.Helper()
		if _, ok, err := s.SendReminder(id, "head"); !ok || err != nil {
			t.Fatalf("SendReminder: %v %v", ok, err)
		}
	}
	id := mustAddReminder(t, s, Reminder{To: "head", Body: "x", Every: "day 09:00", DueAt: 7})

	send(id)
	if err := s.RetryReminder(id, 70, false); err != nil {
		t.Fatal(err)
	}
	if r := mustReminder(t, s, id); r.Status != ReminderPending || r.DueAt != 70 || r.MessageID != 0 || r.Attempts != 1 {
		t.Errorf("after retry: %+v", r)
	}
	// Not sent any more: a second retry changes nothing.
	if err := s.RetryReminder(id, 80, false); err != nil {
		t.Fatal(err)
	}
	if r := mustReminder(t, s, id); r.DueAt != 70 || r.Attempts != 1 {
		t.Errorf("after retry of a pending one: %+v", r)
	}
	send(id)
	if err := s.FinishReminder(id, 900); err != nil {
		t.Fatal(err)
	}
	if r := mustReminder(t, s, id); r.Status != ReminderPending || r.DueAt != 900 || r.MessageID != 0 || r.Attempts != 0 {
		t.Errorf("after finish with a next time: %+v", r)
	}
	send(id)
	if err := s.FinishReminder(id, 0); err != nil {
		t.Fatal(err)
	}
	if r := mustReminder(t, s, id); r.Status != ReminderDone {
		t.Errorf("after finish: %+v", r)
	}
}

// The heartbeat works from a list it read earlier: a reminder cancelled in
// between must not come back.
func TestCancelReminder(t *testing.T) {
	s := openTestStore(t)
	if err := s.CancelReminder(99); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown: %v, want ErrNotFound", err)
	}
	id := mustAddReminder(t, s, Reminder{To: "head", Body: "x", DueAt: 1})
	if _, _, err := s.SendReminder(id, "head"); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelReminder(id); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishReminder(id, 900); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryReminder(id, 1, false); err != nil {
		t.Fatal(err)
	}
	if r := mustReminder(t, s, id); r.Status != ReminderCancelled {
		t.Errorf("reminder = %+v, want cancelled", r)
	}

	done := mustAddReminder(t, s, Reminder{To: "head", Body: "x", DueAt: 1})
	if _, _, err := s.SendReminder(done, "head"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishReminder(done, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelReminder(done); err != nil {
		t.Fatal(err)
	}
	if r := mustReminder(t, s, done); r.Status != ReminderDone {
		t.Errorf("reminder = %+v, want still done", r)
	}
}

func TestMoveReminders(t *testing.T) {
	s := openTestStore(t)
	pending := mustAddReminder(t, s, Reminder{To: "old", Body: "p", DueAt: 1})
	sent := mustAddReminder(t, s, Reminder{To: "old", Body: "s", DueAt: 1})
	cancelled := mustAddReminder(t, s, Reminder{To: "old", Body: "c", DueAt: 1})
	other := mustAddReminder(t, s, Reminder{To: "other", Body: "o", DueAt: 1})
	if _, _, err := s.SendReminder(sent, "old"); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryReminder(sent, 1, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SendReminder(sent, "old"); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelReminder(cancelled); err != nil {
		t.Fatal(err)
	}

	if err := s.MoveReminders("old", "new"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{pending, sent} {
		if r := mustReminder(t, s, id); r.To != "new" || r.Status != ReminderPending || r.MessageID != 0 {
			t.Errorf("moved: %+v", r)
		}
	}
	if r := mustReminder(t, s, sent); r.Attempts != 1 {
		t.Errorf("moved attempts = %d, want 1", r.Attempts)
	}
	if r := mustReminder(t, s, cancelled); r.To != "old" || r.Status != ReminderCancelled {
		t.Errorf("cancelled: %+v", r)
	}
	if r := mustReminder(t, s, other); r.To != "other" {
		t.Errorf("other: %+v", r)
	}
}

// A rename keeps "set by you" true, and names the setter by its new name in
// the open reminders it left for others.
func TestMoveRemindersRenamesTheSetter(t *testing.T) {
	s := openTestStore(t)
	own := mustAddReminder(t, s, Reminder{To: "old", From: "old", Body: "x", DueAt: 1})
	forOther := mustAddReminder(t, s, Reminder{To: "w", From: "old", Body: "x", DueAt: 1})
	sentToOther := mustAddReminder(t, s, Reminder{To: "w", From: "old", Body: "x", DueAt: 1})
	done := mustAddReminder(t, s, Reminder{To: "w", From: "old", Body: "x", DueAt: 1})
	byOther := mustAddReminder(t, s, Reminder{To: "old", From: "w", Body: "x", DueAt: 1})
	for _, id := range []int64{sentToOther, done} {
		if _, ok, err := s.SendReminder(id, "w"); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if err := s.FinishReminder(done, 0); err != nil {
		t.Fatal(err)
	}

	if err := s.MoveReminders("old", "new"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64][3]string{
		own:         {"new", "new", ReminderPending},
		forOther:    {"w", "new", ReminderPending},
		sentToOther: {"w", "new", ReminderSent},
		done:        {"w", "old", ReminderDone},
		byOther:     {"new", "w", ReminderPending},
	} {
		if r := mustReminder(t, s, id); [3]string{r.To, r.From, r.Status} != want {
			t.Errorf("reminder %d = %+v, want to, from, status %v", id, r, want)
		}
	}
}

// A reminder moved after the heartbeat read it must not reach the new name
// under the old one's checks.
func TestSendAndMailSkipAMovedReminder(t *testing.T) {
	s := openStoreWithAgent(t)
	id := mustAddReminder(t, s, Reminder{To: "old", Body: "x", DueAt: 1})
	if err := s.MoveReminders("old", "sre"); err != nil {
		t.Fatal(err)
	}

	if _, ok, err := s.SendReminder(id, "old"); ok || err != nil {
		t.Errorf("SendReminder to the old name: %v %v, want no-op", ok, err)
	}
	if ok, err := s.MailReminder(id, "old", 0); ok || err != nil {
		t.Errorf("MailReminder to the old name: %v %v, want no-op", ok, err)
	}
	if r := mustReminder(t, s, id); r.Status != ReminderPending {
		t.Errorf("reminder = %+v, want still pending", r)
	}
	for _, name := range []string{"old", "sre"} {
		if msgs, err := s.ListMessages(name, 0); err != nil || len(msgs) != 0 {
			t.Errorf("messages to %s = %+v %v, want none", name, msgs, err)
		}
	}
	if mail, err := s.ListInboxMessages("sre", "", 0); err != nil || len(mail) != 0 {
		t.Errorf("mail = %+v %v, want none", mail, err)
	}
}
