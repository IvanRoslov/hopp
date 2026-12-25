package heartbeat

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/IvanRoslov/hopp/internal/activity"
	"github.com/IvanRoslov/hopp/internal/bus"
	"github.com/IvanRoslov/hopp/internal/remind"
	"github.com/IvanRoslov/hopp/internal/store"
)

// clock is the fake now of a test; it starts on a fixed Friday noon.
type clock struct{ t time.Time }

func newClock() *clock {
	return &clock{t: time.Date(2026, 12, 25, 12, 0, 0, 0, time.Local)}
}

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func reminderBeat(st *store.Store, c *clock, getActivity func(string) (activity.State, bool), wake func(string)) *Heartbeat {
	hb := New(st, bus.New(st), testConfig(), getActivity, wake)
	hb.nowFunc = c.now
	return hb
}

func noWake(string) {}

func addReminder(t *testing.T, st *store.Store, r store.Reminder) int64 {
	t.Helper()
	id, err := st.AddReminder(r)
	if err != nil {
		t.Fatalf("AddReminder: %v", err)
	}
	return id
}

func getReminder(t *testing.T, st *store.Store, id int64) store.Reminder {
	t.Helper()
	r, err := st.GetReminder(id)
	if err != nil {
		t.Fatalf("GetReminder: %v", err)
	}
	return r
}

func tickReminders(t *testing.T, hb *Heartbeat) {
	t.Helper()
	if err := hb.TickReminders(context.Background()); err != nil {
		t.Fatalf("TickReminders: %v", err)
	}
}

func setStatus(t *testing.T, st *store.Store, msgID int64, status string) {
	t.Helper()
	if err := st.UpdateMessageStatus(msgID, status, 1, 0, ""); err != nil {
		t.Fatalf("UpdateMessageStatus: %v", err)
	}
}

// onlyMessage returns the single message addressed to id.
func onlyMessage(t *testing.T, st *store.Store, id string) store.Message {
	t.Helper()
	msgs := messagesTo(t, st, id)
	if len(msgs) != 1 {
		t.Fatalf("messages to %s = %+v, want exactly one", id, msgs)
	}
	return msgs[0]
}

func mailOf(t *testing.T, st *store.Store, name string) []store.InboxMessage {
	t.Helper()
	msgs, err := st.ListInboxMessages(name, "", 0)
	if err != nil {
		t.Fatalf("ListInboxMessages: %v", err)
	}
	return msgs
}

func TestReminderNotDueSendsNothing(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	id := addReminder(t, st, store.Reminder{To: "a", Body: "later", DueAt: c.t.Add(time.Second).Unix()})

	tickReminders(t, reminderBeat(st, c, unknownActivity, noWake))

	if msgs := messagesTo(t, st, "a"); len(msgs) != 0 {
		t.Fatalf("messages = %+v, want none before the due time", msgs)
	}
	if r := getReminder(t, st, id); r.Status != store.ReminderPending {
		t.Errorf("status = %s, want pending", r.Status)
	}
}

func TestReminderReachesAnIdleRecipientOnce(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	id := addReminder(t, st, store.Reminder{To: "a", Body: "check the build", DueAt: c.t.Unix()})

	var woke []string
	hb := reminderBeat(st, c, fixedActivity(activity.Idle), func(to string) { woke = append(woke, to) })
	for range 3 {
		tickReminders(t, hb)
		c.advance(reminderInterval)
	}

	m := onlyMessage(t, st, "a")
	if m.Body != getReminder(t, st, id).Text() || m.FromSession != "" {
		t.Errorf("message = %+v, want the reminder's text from the daemon", m)
	}
	if len(woke) != 1 || woke[0] != "a" {
		t.Errorf("woke = %v, want a once", woke)
	}
	evs := eventsOfType(t, st, "message.queued")
	if len(evs) != 1 || evs[0].SessionID != "a" || evs[0].Data["to"] != "a" {
		t.Errorf("message.queued = %+v, want one for a", evs)
	}
}

func TestReminderWaitsForARecipientThatCannotTakeIt(t *testing.T) {
	for _, busy := range []activity.State{activity.Active, activity.Exited, activity.Blocked, activity.WaitingInput} {
		t.Run(string(busy), func(t *testing.T) {
			st := openTestStore(t)
			c := newClock()
			addSession(t, st, "a", "", "running", string(busy), 0)
			// A mailbox must not take a reminder away from a live session.
			if err := st.AddMailbox("a"); err != nil {
				t.Fatalf("AddMailbox: %v", err)
			}
			addReminder(t, st, store.Reminder{To: "a", Body: "x", DueAt: c.t.Unix()})

			state := busy
			hb := reminderBeat(st, c, func(string) (activity.State, bool) { return state, true }, noWake)
			tickReminders(t, hb)
			if msgs := messagesTo(t, st, "a"); len(msgs) != 0 {
				t.Fatalf("messages = %+v, want none while %s", msgs, busy)
			}
			if mail := mailOf(t, st, "a"); len(mail) != 0 {
				t.Fatalf("mail = %+v, want none while the session is live", mail)
			}

			state = activity.Idle
			tickReminders(t, hb)
			onlyMessage(t, st, "a")
		})
	}
}

func TestReminderWithAFailedOrLostMessageIsSentAgain(t *testing.T) {
	lose := map[string]func(*testing.T, *store.Store, int64){
		"failed": func(t *testing.T, st *store.Store, msgID int64) { setStatus(t, st, msgID, "failed") },
		"gone": func(t *testing.T, st *store.Store, _ int64) {
			if err := st.PurgeOld(time.Now().Add(time.Hour).Unix()); err != nil {
				t.Fatalf("PurgeOld: %v", err)
			}
		},
	}
	for name, loseMessage := range lose {
		t.Run(name, func(t *testing.T) {
			st := openTestStore(t)
			c := newClock()
			addSession(t, st, "a", "", "running", "idle", 0)
			id := addReminder(t, st, store.Reminder{To: "a", Body: "x", DueAt: c.t.Unix()})
			hb := reminderBeat(st, c, unknownActivity, noWake)
			tickReminders(t, hb)
			first := getReminder(t, st, id).MessageID

			loseMessage(t, st, first)
			tickReminders(t, hb)
			if r := getReminder(t, st, id); r.Status != store.ReminderPending || r.DueAt != c.t.Add(time.Minute).Unix() {
				t.Fatalf("reminder = %+v, want pending for a minute later", r)
			}
			c.advance(time.Minute)
			tickReminders(t, hb)

			r := getReminder(t, st, id)
			if r.Status != store.ReminderSent || r.MessageID == first {
				t.Fatalf("reminder = %+v, want sent with a new message", r)
			}
			if m, err := st.GetMessage(r.MessageID); err != nil || m.Status != "queued" {
				t.Fatalf("message = %+v, %v; want a queued one", m, err)
			}
		})
	}
}

const maybeReceived = "[hopp] You may have received this already: check whether it is done before you act. "

// failSentAs fails the message of a sent reminder the way the queue does.
func failSentAs(t *testing.T, st *store.Store, id int64, attempts int, reason string) {
	t.Helper()
	if err := st.UpdateMessageStatus(getReminder(t, st, id).MessageID, "failed", attempts, 0, reason); err != nil {
		t.Fatal(err)
	}
}

func lastMessage(t *testing.T, st *store.Store, id string) store.Message {
	t.Helper()
	msgs := messagesTo(t, st, id)
	if len(msgs) == 0 {
		t.Fatalf("no message to %s", id)
	}
	last := msgs[0]
	for _, m := range msgs {
		if m.ID > last.ID {
			last = m
		}
	}
	return last
}

// INV-012's exception: a copy sent after a failure that does not prove the
// text stayed here says that it may be the second one.
func TestARepeatedReminderSaysItMayHaveArrivedAlready(t *testing.T) {
	for _, source := range []string{store.ReminderSet, store.ReminderWatch} {
		for name, tc := range map[string]struct {
			attempts int
			reason   string
			gone     bool
			marked   bool
		}{
			"timed out in the queue":       {0, "timeout", false, false},
			"recipient gone":               {0, "recipient_gone", false, false},
			"recipient unavailable":        {0, "recipient_unavailable", false, false},
			"nothing written":              {1, "claude_not_sent", false, false},
			"gone after a paste":           {1, "recipient_gone", false, true},
			"unconfirmed":                  {1, "delivery_unconfirmed", false, true},
			"a code nobody knows":          {0, "a_new_code", false, true},
			"no reason":                    {0, "", false, true},
			"the message row is no longer": {0, "", true, true},
		} {
			t.Run(source+" "+name, func(t *testing.T) {
				st := openTestStore(t)
				c := newClock()
				addSession(t, st, "a", "", "running", "idle", 0)
				id := addReminder(t, st, store.Reminder{To: "a", Body: "do it", Source: source, DueAt: c.t.Unix()})
				hb := reminderBeat(st, c, unknownActivity, noWake)
				tickReminders(t, hb)
				first := onlyMessage(t, st, "a").Body
				if strings.HasPrefix(first, maybeReceived) {
					t.Fatalf("the first copy is marked: %q", first)
				}
				if tc.gone {
					if err := st.PurgeOld(time.Now().Add(time.Hour).Unix()); err != nil {
						t.Fatal(err)
					}
				} else {
					failSentAs(t, st, id, tc.attempts, tc.reason)
				}
				tickReminders(t, hb)
				c.advance(time.Minute)
				tickReminders(t, hb)

				want := first
				if tc.marked {
					want = maybeReceived + strings.TrimPrefix(first, "[hopp] ")
				}
				if got := lastMessage(t, st, "a"); got.Body != want || got.Status != "queued" {
					t.Errorf("second copy = %+v, want %q", got, want)
				}
			})
		}
	}
}

// The mark stays through failures that prove nothing was sent, a rename and
// the mailbox, and goes with the occurrence.
func TestTheMarkLastsForTheOccurrence(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	if err := st.AddMailbox("b"); err != nil {
		t.Fatal(err)
	}
	id := addReminder(t, st, store.Reminder{To: "a", Body: "x", Every: "day 09:00", DueAt: c.t.Unix()})
	hb := reminderBeat(st, c, unknownActivity, noWake)
	resend := func() {
		t.Helper()
		tickReminders(t, hb)
		c.advance(time.Hour)
		tickReminders(t, hb)
	}
	tickReminders(t, hb)
	failSentAs(t, st, id, 1, "delivery_unconfirmed")
	resend()
	failSentAs(t, st, id, 0, "timeout")
	resend()
	if m := lastMessage(t, st, "a"); !strings.HasPrefix(m.Body, maybeReceived) {
		t.Fatalf("after a sure failure = %q, want still marked", m.Body)
	}
	failSentAs(t, st, id, 0, "timeout")
	tickReminders(t, hb)
	if err := st.MoveReminders("a", "b"); err != nil {
		t.Fatal(err)
	}
	c.advance(time.Hour)
	tickReminders(t, hb)
	mail := mailOf(t, st, "b")
	if len(mail) != 1 || !strings.HasPrefix(mail[0].Body, maybeReceived) {
		t.Fatalf("mail = %+v, want one marked letter", mail)
	}

	if _, ok, err := st.NextUnreadInboxMessage("b"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	c.advance(24 * time.Hour)
	tickReminders(t, hb)
	mail = mailOf(t, st, "b")
	if len(mail) != 2 || strings.HasPrefix(mail[1].Body, maybeReceived) {
		t.Fatalf("mail = %+v, want an unmarked second letter", mail)
	}
}

func TestAReminderThatArrivedStartsUnmarked(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	id := addReminder(t, st, store.Reminder{To: "a", Body: "x", Every: "day 09:00", DueAt: c.t.Unix()})
	hb := reminderBeat(st, c, unknownActivity, noWake)
	tickReminders(t, hb)
	failSentAs(t, st, id, 1, "delivery_unconfirmed")
	tickReminders(t, hb)
	c.advance(time.Minute)
	tickReminders(t, hb)
	setStatus(t, st, getReminder(t, st, id).MessageID, "delivered")
	tickReminders(t, hb)
	c.advance(24 * time.Hour)
	tickReminders(t, hb)
	if m := lastMessage(t, st, "a"); strings.HasPrefix(m.Body, maybeReceived) || len(messagesTo(t, st, "a")) != 3 {
		t.Errorf("next occurrence = %q, want it unmarked", m.Body)
	}
}

// A message on its way when the session is renamed may still arrive.
func TestASentReminderThatIsMovedIsMarked(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	addSession(t, st, "b", "", "running", "idle", 0)
	addReminder(t, st, store.Reminder{To: "a", Body: "sent", DueAt: c.t.Unix()})
	addReminder(t, st, store.Reminder{To: "a", Body: "pending", DueAt: c.t.Add(time.Hour).Unix()})
	hb := reminderBeat(st, c, unknownActivity, noWake)
	tickReminders(t, hb)
	if err := st.MoveReminders("a", "b"); err != nil {
		t.Fatal(err)
	}
	c.advance(time.Hour)
	tickReminders(t, hb)
	msgs := messagesTo(t, st, "b")
	if len(msgs) != 2 {
		t.Fatalf("messages = %+v, want two", msgs)
	}
	for _, m := range msgs {
		if marked := strings.HasPrefix(m.Body, maybeReceived); marked != strings.HasSuffix(m.Body, ": sent") {
			t.Errorf("%q: marked = %v", m.Body, marked)
		}
	}
}

func TestARepeatAddsNoSecondLetterWhileTheLastIsUnread(t *testing.T) {
	setup := func(t *testing.T) (*store.Store, *clock, *Heartbeat, int64) {
		st := openTestStore(t)
		c := newClock()
		for _, box := range []string{"a", "b"} {
			if err := st.AddMailbox(box); err != nil {
				t.Fatal(err)
			}
		}
		id := addReminder(t, st, store.Reminder{To: "a", Body: "x", Every: "day 09:00", DueAt: c.t.Unix()})
		hb := reminderBeat(st, c, unknownActivity, noWake)
		tickReminders(t, hb)
		c.advance(24 * time.Hour)
		return st, c, hb, id
	}

	t.Run("unread", func(t *testing.T) {
		st, c, hb, id := setup(t)
		for range 3 {
			tickReminders(t, hb)
			if r := getReminder(t, st, id); r.Status != store.ReminderPending || r.DueAt != nextOf(t, "day 09:00", c.t) {
				t.Fatalf("reminder = %+v, want pending for the next day", r)
			}
			c.advance(24 * time.Hour)
		}
		if mail := mailOf(t, st, "a"); len(mail) != 1 {
			t.Fatalf("mail = %+v, want the one unread letter", mail)
		}
		if _, ok, err := st.NextUnreadInboxMessage("a"); !ok || err != nil {
			t.Fatal(ok, err)
		}
		tickReminders(t, hb)
		if n, _ := st.CountUnreadInbox("a"); n != 1 {
			t.Errorf("unread = %d, want a new letter once the last was read", n)
		}
	})
	t.Run("the mailbox was made anew", func(t *testing.T) {
		st, _, hb, _ := setup(t)
		if err := st.RemoveMailbox("a"); err != nil {
			t.Fatal(err)
		}
		if err := st.AddMailbox("a"); err != nil {
			t.Fatal(err)
		}
		tickReminders(t, hb)
		if mail := mailOf(t, st, "a"); len(mail) != 1 {
			t.Errorf("mail = %+v, want a new letter", mail)
		}
	})
	t.Run("moved to another mailbox", func(t *testing.T) {
		st, _, hb, _ := setup(t)
		if err := st.MoveReminders("a", "b"); err != nil {
			t.Fatal(err)
		}
		tickReminders(t, hb)
		if a, b := mailOf(t, st, "a"), mailOf(t, st, "b"); len(a) != 1 || len(b) != 1 {
			t.Errorf("mail = %+v and %+v, want one letter in each", a, b)
		}
	})
	t.Run("live again", func(t *testing.T) {
		st, _, hb, _ := setup(t)
		addSession(t, st, "a", "", "running", "idle", 0)
		tickReminders(t, hb)
		onlyMessage(t, st, "a")
	})
}

func TestReminderStaysSentWhileItsMessageIsOnTheWay(t *testing.T) {
	// accepted is not final: the queue can still requeue or fail it.
	for _, status := range []string{"queued", "delivering", "accepted"} {
		t.Run(status, func(t *testing.T) {
			st := openTestStore(t)
			c := newClock()
			addSession(t, st, "a", "", "running", "idle", 0)
			id := addReminder(t, st, store.Reminder{To: "a", Body: "x", DueAt: c.t.Unix()})
			hb := reminderBeat(st, c, unknownActivity, noWake)
			tickReminders(t, hb)
			setStatus(t, st, getReminder(t, st, id).MessageID, status)

			tickReminders(t, hb)

			onlyMessage(t, st, "a")
			if r := getReminder(t, st, id); r.Status != store.ReminderSent {
				t.Errorf("status = %s, want sent", r.Status)
			}
		})
	}
}

func TestDeliveredOneTimeReminderIsDone(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	id := addReminder(t, st, store.Reminder{To: "a", Body: "x", DueAt: c.t.Unix()})
	hb := reminderBeat(st, c, unknownActivity, noWake)
	tickReminders(t, hb)
	setStatus(t, st, getReminder(t, st, id).MessageID, "delivered")

	tickReminders(t, hb)

	if r := getReminder(t, st, id); r.Status != store.ReminderDone {
		t.Errorf("status = %s, want done", r.Status)
	}
	onlyMessage(t, st, "a")
}

func TestAcceptedReminderThatThenFailsIsSentAgain(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	id := addReminder(t, st, store.Reminder{To: "a", Body: "x", DueAt: c.t.Unix()})
	hb := reminderBeat(st, c, unknownActivity, noWake)
	tickReminders(t, hb)
	setStatus(t, st, getReminder(t, st, id).MessageID, "accepted")
	tickReminders(t, hb)

	failSent(t, st, id)
	tickReminders(t, hb)
	c.advance(time.Minute)
	tickReminders(t, hb)

	if n := len(messagesTo(t, st, "a")); n != 2 {
		t.Fatalf("%d messages, want the reminder sent again", n)
	}
}

// A row the store refuses is logged; the rows after it are still handled, in
// both halves of a pass.
func TestOneBadReminderDoesNotStopTheOthers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hopp.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	c := newClock()
	for _, name := range []string{"bad", "good"} {
		addSession(t, st, name, "", "running", "idle", 0)
	}
	// The bad ones are due first, so each pass meets them first.
	add := func(to string, due time.Time) int64 {
		return addReminder(t, st, store.Reminder{To: to, Body: "x", DueAt: due.Unix()})
	}
	badSent, goodSent := add("bad", c.t.Add(-time.Hour)), add("good", c.t)
	hb := reminderBeat(st, c, unknownActivity, noWake)
	tickReminders(t, hb)
	for _, id := range []int64{badSent, goodSent} {
		setStatus(t, st, getReminder(t, st, id).MessageID, "delivered")
	}
	badDue, goodDue := add("bad", c.t.Add(-time.Hour)), add("good", c.t)

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER refuse_bad BEFORE UPDATE ON reminders
		WHEN OLD.to_session = 'bad' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	tickReminders(t, hb)

	for id, want := range map[int64]string{
		badSent: store.ReminderSent, goodSent: store.ReminderDone,
		badDue: store.ReminderPending, goodDue: store.ReminderSent,
	} {
		if r := getReminder(t, st, id); r.Status != want {
			t.Errorf("reminder %d to %s = %s, want %s", id, r.To, r.Status, want)
		}
	}
}

// failSent marks the queued message of a sent reminder failed.
func failSent(t *testing.T, st *store.Store, id int64) {
	t.Helper()
	r := getReminder(t, st, id)
	if r.Status != store.ReminderSent {
		t.Fatalf("reminder = %+v, want sent", r)
	}
	setStatus(t, st, r.MessageID, "failed")
}

func TestReminderThatKeepsFailingIsRetriedWithAGrowingPause(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	id := addReminder(t, st, store.Reminder{To: "a", Body: "x", DueAt: c.t.Unix()})
	hb := reminderBeat(st, c, unknownActivity, noWake)
	tickReminders(t, hb)

	// The first failure is seen now; each retry fails as soon as it is sent.
	start := c.t
	failSent(t, st, id)
	tickReminders(t, hb)
	for i, at := range []time.Duration{time.Minute, 3 * time.Minute, 7 * time.Minute} {
		c.t = start.Add(at - time.Second)
		tickReminders(t, hb)
		if n := len(messagesTo(t, st, "a")); n != i+1 {
			t.Fatalf("just before +%v: %d messages, want %d", at, n, i+1)
		}
		c.t = start.Add(at)
		tickReminders(t, hb)
		if n := len(messagesTo(t, st, "a")); n != i+2 {
			t.Fatalf("at +%v: %d messages, want %d", at, n, i+2)
		}
		failSent(t, st, id)
		tickReminders(t, hb)
	}

	for range 20 {
		c.advance(maxRetryPause)
		tickReminders(t, hb)
		failSent(t, st, id)
		tickReminders(t, hb)
	}
	if r := getReminder(t, st, id); r.DueAt != c.t.Add(24*time.Hour).Unix() {
		t.Errorf("due in %v, want 24h", time.Unix(r.DueAt, 0).Sub(c.t))
	}
}

func TestRepeatThatArrivedStartsAfresh(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	id := addReminder(t, st, store.Reminder{To: "a", Body: "x", Every: "day 09:00", DueAt: c.t.Unix()})
	hb := reminderBeat(st, c, unknownActivity, noWake)
	tickReminders(t, hb)
	for range 2 {
		failSent(t, st, id)
		tickReminders(t, hb)
		c.advance(time.Hour)
		tickReminders(t, hb)
	}

	setStatus(t, st, getReminder(t, st, id).MessageID, "delivered")
	tickReminders(t, hb)

	r := getReminder(t, st, id)
	if r.Status != store.ReminderPending || r.Attempts != 0 || r.DueAt != nextOf(t, "day 09:00", c.t) {
		t.Errorf("reminder = %+v, want the next occurrence with no attempts", r)
	}
}

func TestRetryPause(t *testing.T) {
	for attempts, want := range map[int]time.Duration{
		0:           time.Minute,
		1:           2 * time.Minute,
		2:           4 * time.Minute,
		10:          1024 * time.Minute,
		11:          24 * time.Hour,
		63:          24 * time.Hour,
		64:          24 * time.Hour,
		math.MaxInt: 24 * time.Hour,
	} {
		if got := retryPause(attempts); got != want {
			t.Errorf("retryPause(%d) = %v, want %v", attempts, got, want)
		}
	}
}

// nextOf is when a repeat with schedule every falls due after now.
func nextOf(t *testing.T, every string, now time.Time) int64 {
	t.Helper()
	e, err := remind.ParseEvery(every)
	if err != nil {
		t.Fatalf("ParseEvery: %v", err)
	}
	return e.Next(now).Unix()
}

func TestOverdueRepeatArrivesOnceAndWaitsForItsNextTime(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	due := c.t.AddDate(0, 0, -28).Unix()
	id := addReminder(t, st, store.Reminder{To: "a", Body: "weekly", Every: "fri 09:00", DueAt: due})
	hb := reminderBeat(st, c, unknownActivity, noWake)

	tickReminders(t, hb)
	setStatus(t, st, getReminder(t, st, id).MessageID, "delivered")
	tickReminders(t, hb)
	tickReminders(t, hb)

	onlyMessage(t, st, "a")
	r := getReminder(t, st, id)
	if r.Status != store.ReminderPending || r.DueAt != nextOf(t, "fri 09:00", c.t) {
		t.Errorf("reminder = %+v, want pending for next Friday 09:00", r)
	}
}

func TestReminderForAnAbsentRecipientGoesToItsMailbox(t *testing.T) {
	// A session that ended and a name that never had one are both off.
	for _, ended := range []bool{true, false} {
		st := openTestStore(t)
		c := newClock()
		if ended {
			addSession(t, st, "a", "", "killed", "exited", 0)
		}
		if err := st.AddMailbox("a"); err != nil {
			t.Fatalf("AddMailbox: %v", err)
		}
		once := addReminder(t, st, store.Reminder{To: "a", Body: "once", DueAt: c.t.Unix()})
		repeat := addReminder(t, st, store.Reminder{To: "a", Body: "daily", Every: "day 09:00", DueAt: c.t.Unix()})
		hb := reminderBeat(st, c, unknownActivity, noWake)

		tickReminders(t, hb)
		tickReminders(t, hb)

		if mail := mailOf(t, st, "a"); len(mail) != 2 {
			t.Fatalf("ended=%v: mail = %+v, want each reminder once", ended, mail)
		}
		if msgs := messagesTo(t, st, "a"); len(msgs) != 0 {
			t.Errorf("ended=%v: messages = %+v, want none", ended, msgs)
		}
		if r := getReminder(t, st, once); r.Status != store.ReminderDone {
			t.Errorf("ended=%v: one-time status = %s, want done", ended, r.Status)
		}
		r := getReminder(t, st, repeat)
		if r.Status != store.ReminderPending || r.DueAt != nextOf(t, "day 09:00", c.t) {
			t.Errorf("ended=%v: repeat = %+v, want pending for tomorrow 09:00", ended, r)
		}
	}
}

func TestReminderWithoutAMailboxWaitsUntilTheRecipientIsLive(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	id := addReminder(t, st, store.Reminder{To: "a", Body: "x", DueAt: c.t.Unix()})
	hb := reminderBeat(st, c, unknownActivity, noWake)

	tickReminders(t, hb)
	if r := getReminder(t, st, id); r.Status != store.ReminderPending {
		t.Fatalf("status = %s, want pending while the recipient is off", r.Status)
	}
	if msgs := messagesTo(t, st, "a"); len(msgs) != 0 {
		t.Fatalf("messages = %+v, want none", msgs)
	}

	addSession(t, st, "a", "", "spawning", "idle", 0)
	c.advance(48 * time.Hour)
	tickReminders(t, hb)
	onlyMessage(t, st, "a")
}

func TestARestartDoesNotResend(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	addReminder(t, st, store.Reminder{To: "a", Body: "x", DueAt: c.t.Unix()})

	tickReminders(t, reminderBeat(st, c, unknownActivity, noWake))
	tickReminders(t, reminderBeat(st, c, unknownActivity, noWake))

	onlyMessage(t, st, "a")
}

func TestLongReminderBodyArrivesWhole(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	body := strings.Repeat("say \"hi\"\n'bye' `x` $y\n", 250)
	if len(body) < 5<<10 {
		t.Fatalf("body is %d bytes, want at least 5 KB", len(body))
	}
	addReminder(t, st, store.Reminder{To: "a", Body: body, DueAt: c.t.Unix(), Source: store.ReminderWatch})

	tickReminders(t, reminderBeat(st, c, unknownActivity, noWake))

	if m := onlyMessage(t, st, "a"); m.Body != "[hopp] "+body {
		t.Errorf("body changed: %d bytes, want %d", len(m.Body), len(body)+7)
	}
}

// A schedule that cannot be read has no next time: the reminder arrives once
// and ends, instead of coming back on every check.
func TestReminderWithAnUnreadableScheduleArrivesOnce(t *testing.T) {
	st := openTestStore(t)
	c := newClock()
	addSession(t, st, "a", "", "running", "idle", 0)
	id := addReminder(t, st, store.Reminder{To: "a", Body: "x", Every: "sometimes", DueAt: c.t.Unix()})
	hb := reminderBeat(st, c, unknownActivity, noWake)

	tickReminders(t, hb)
	setStatus(t, st, getReminder(t, st, id).MessageID, "delivered")
	tickReminders(t, hb)
	tickReminders(t, hb)

	onlyMessage(t, st, "a")
	if r := getReminder(t, st, id); r.Status != store.ReminderDone {
		t.Errorf("status = %s, want done", r.Status)
	}
}

// Run checks reminders at once, a stuck summary sweep does not hold that up,
// and Run returns when its context ends.
func TestRunDeliversRemindersWhileTheSummaryIsStuck(t *testing.T) {
	st := openTestStore(t)
	addSession(t, st, "p", "", "running", "idle", 0)
	addSession(t, st, "c1", "p", "running", "idle", stale())
	addSession(t, st, "a", "", "running", "idle", 0)
	addReminder(t, st, store.Reminder{To: "a", Body: "x", DueAt: time.Now().Unix()})

	release := make(chan struct{})
	woke := make(chan string, 8)
	hb := New(st, bus.New(st), testConfig(), func(id string) (activity.State, bool) {
		if id == "p" {
			<-release
		}
		return activity.Idle, true
	}, func(to string) { woke <- to })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		hb.Run(ctx)
	}()

	select {
	case to := <-woke:
		if to != "a" {
			t.Errorf("woke %s, want a", to)
		}
	case <-time.After(5 * time.Second):
		t.Error("the reminder was not delivered")
	}

	cancel()
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}
