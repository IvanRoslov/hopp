package api

import (
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/IvanRoslov/hopp/internal/store"
)

type reminderOut struct {
	ID        int64  `json:"id"`
	To        string `json:"to"`
	From      string `json:"from"`
	Body      string `json:"body"`
	Every     string `json:"every"`
	Source    string `json:"source"`
	Status    string `json:"status"`
	DueAt     int64  `json:"due_at"`
	Attempts  int    `json:"attempts"`
	CreatedAt int64  `json:"created_at"`
}

func addReminder(t *testing.T, e apiEnv, body map[string]any) reminderOut {
	t.Helper()
	var out reminderOut
	if code := e.call(t, "POST", "/v1/reminders", body, &out); code != http.StatusCreated {
		t.Fatalf("POST /v1/reminders %v: %d", body, code)
	}
	return out
}

func listReminderIDs(t *testing.T, e apiEnv, query string) []int64 {
	t.Helper()
	var out struct {
		Reminders []reminderOut `json:"reminders"`
	}
	if code := e.call(t, "GET", "/v1/reminders"+query, nil, &out); code != http.StatusOK {
		t.Fatalf("list %s: %d", query, code)
	}
	ids := []int64{}
	for _, r := range out.Reminders {
		ids = append(ids, r.ID)
	}
	return ids
}

func in(d time.Duration) int64 { return time.Now().Add(d).Unix() }

func TestReminderCreate(t *testing.T) {
	e := newAPIEnv(t)
	e.create(t, map[string]any{"dir": t.TempDir(), "id": "s1"})
	due := in(time.Hour)
	r := addReminder(t, e, map[string]any{"from": "s1", "to": "s1", "body": "check the build", "due_at": due})
	if r.ID == 0 || r.To != "s1" || r.From != "s1" || r.Body != "check the build" || r.Every != "" ||
		r.Source != "reminder" || r.Status != "pending" || r.DueAt != due || r.CreatedAt == 0 {
		t.Errorf("reminder = %+v", r)
	}
	// A repeat gets its first time from the server.
	w := addReminder(t, e, map[string]any{"to": "s1", "body": "report", "every": "mon 10:00"})
	at := time.Unix(w.DueAt, 0)
	if w.From != "" || w.Every != "mon 10:00" || at.Weekday() != time.Monday || at.Hour() != 10 || at.Minute() != 0 ||
		!at.After(time.Now()) || at.After(time.Now().Add(8*24*time.Hour)) {
		t.Errorf("repeat = %+v, due %v", w, at)
	}
	// A call that was slow to arrive is not refused.
	addReminder(t, e, map[string]any{"to": "s1", "body": "x", "due_at": in(-30 * time.Second)})

	evs, err := e.st.ListEvents(0, 0, "s1")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evs {
		found = found || ev.Type == "reminder.added"
	}
	if !found {
		t.Error("no reminder.added event")
	}
}

func TestReminderRecipientMayBeOffOrAMailbox(t *testing.T) {
	e := newAPIEnv(t)
	e.create(t, map[string]any{"dir": t.TempDir(), "id": "off"})
	if code := e.call(t, "POST", "/v1/sessions/off/kill", nil, nil); code >= 300 {
		t.Fatalf("kill: %d", code)
	}
	if err := e.st.AddMailbox("box"); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"off", "box"} {
		addReminder(t, e, map[string]any{"to": to, "body": "x", "due_at": in(time.Hour)})
	}
}

func TestReminderRefusalsStoreNothing(t *testing.T) {
	e := newAPIEnv(t)
	e.create(t, map[string]any{"dir": t.TempDir(), "id": "s1"})
	due := in(time.Hour)
	for _, tc := range []struct {
		name   string
		body   map[string]any
		status int
		code   string
	}{
		{"past", map[string]any{"to": "s1", "body": "x", "due_at": in(-2 * time.Minute)}, 400, "bad_request"},
		{"zero time", map[string]any{"to": "s1", "body": "x", "due_at": 0}, 400, "bad_request"},
		{"blank text", map[string]any{"to": "s1", "body": " \n\t", "due_at": due}, 400, "bad_request"},
		{"bad clock", map[string]any{"to": "s1", "body": "x", "every": "mon 25:00"}, 400, "bad_request"},
		{"no time", map[string]any{"to": "s1", "body": "x"}, 400, "bad_request"},
		{"two times", map[string]any{"to": "s1", "body": "x", "due_at": due, "every": "day 10:00"}, 400, "bad_request"},
		{"no recipient", map[string]any{"body": "x", "due_at": due}, 400, "bad_request"},
		{"unknown recipient", map[string]any{"to": "ghost", "body": "x", "due_at": due}, 404, "session_not_found"},
		{"unknown sender", map[string]any{"from": "ghost", "to": "s1", "body": "x", "due_at": due}, 400, "bad_request"},
	} {
		if code, ecode := sessErrCode(t, e, "POST", "/v1/reminders", tc.body); code != tc.status || ecode != tc.code {
			t.Errorf("%s: %d %q, want %d %q", tc.name, code, ecode, tc.status, tc.code)
		}
	}
	if got := listReminderIDs(t, e, "?all=true"); len(got) != 0 {
		t.Errorf("stored after refusals: %v", got)
	}
}

func TestReminderLimit(t *testing.T) {
	e := newAPIEnv(t)
	e.create(t, map[string]any{"dir": t.TempDir(), "id": "s1"})
	body := map[string]any{"to": "s1", "body": "x", "due_at": in(time.Hour)}
	for i := 0; i < store.MaxPendingReminders; i++ {
		addReminder(t, e, body)
	}
	if code, ecode := sessErrCode(t, e, "POST", "/v1/reminders", body); code != http.StatusConflict || ecode != "too_many_reminders" {
		t.Errorf("over the limit: %d %q", code, ecode)
	}
	if got := listReminderIDs(t, e, "?all=true"); len(got) != store.MaxPendingReminders {
		t.Errorf("stored %d", len(got))
	}
}

func TestReminderListAndCancel(t *testing.T) {
	e := newAPIEnv(t)
	e.create(t, map[string]any{"dir": t.TempDir(), "id": "s1"})
	e.create(t, map[string]any{"dir": t.TempDir(), "id": "s2"})
	a := addReminder(t, e, map[string]any{"to": "s1", "body": "a", "due_at": in(2 * time.Hour)})
	b := addReminder(t, e, map[string]any{"to": "s2", "body": "b", "due_at": in(time.Hour)})
	watch, err := e.st.AddReminder(store.Reminder{To: "s1", Body: "w", Source: store.ReminderWatch, DueAt: in(3 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string][]int64{
		"":       {b.ID, a.ID, watch},
		"?to=s1": {a.ID, watch},
	} {
		if got := listReminderIDs(t, e, q); !reflect.DeepEqual(got, want) {
			t.Errorf("%q -> %v, want %v", q, got, want)
		}
	}
	if _, ok, err := e.st.SendReminder(a.ID, "s1"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := e.st.RetryReminder(a.ID, a.DueAt, false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // cancelling twice changes nothing
		var got reminderOut
		if code := e.call(t, "POST", fmt.Sprintf("/v1/reminders/%d/cancel", a.ID), nil, &got); code != http.StatusOK ||
			got.ID != a.ID || got.Status != "cancelled" || got.Attempts != 1 {
			t.Fatalf("cancel: %d %+v", code, got)
		}
	}
	if got := listReminderIDs(t, e, "?to=s1"); !reflect.DeepEqual(got, []int64{watch}) {
		t.Errorf("open after cancel = %v", got)
	}
	if got := listReminderIDs(t, e, "?to=s1&all=true"); !reflect.DeepEqual(got, []int64{a.ID, watch}) {
		t.Errorf("all after cancel = %v", got)
	}
	for _, id := range []string{"999", "nope"} {
		if code, ecode := sessErrCode(t, e, "POST", "/v1/reminders/"+id+"/cancel", nil); code != http.StatusNotFound || ecode != "reminder_not_found" {
			t.Errorf("cancel %s: %d %q", id, code, ecode)
		}
	}
}

func TestReminderMove(t *testing.T) {
	e := newAPIEnv(t)
	e.create(t, map[string]any{"dir": t.TempDir(), "id": "s1"})
	e.create(t, map[string]any{"dir": t.TempDir(), "id": "s2"})
	if err := e.st.AddMailbox("box"); err != nil {
		t.Fatal(err)
	}
	a := addReminder(t, e, map[string]any{"to": "s1", "body": "a", "due_at": in(time.Hour)})
	for _, tc := range []struct {
		body   map[string]any
		status int
		code   string
	}{
		{map[string]any{"from": "s1", "to": "ghost"}, 404, "session_not_found"},
		{map[string]any{"from": "s1"}, 400, "bad_request"},
		{map[string]any{"to": "s2"}, 400, "bad_request"},
	} {
		if code, ecode := sessErrCode(t, e, "POST", "/v1/reminders/move", tc.body); code != tc.status || ecode != tc.code {
			t.Errorf("%v: %d %q, want %d %q", tc.body, code, ecode, tc.status, tc.code)
		}
	}
	if got := listReminderIDs(t, e, "?to=s1"); !reflect.DeepEqual(got, []int64{a.ID}) {
		t.Errorf("after refused moves = %v", got)
	}
	from := "s1"
	for _, to := range []string{"s2", "box"} {
		if code := e.call(t, "POST", "/v1/reminders/move", map[string]any{"from": from, "to": to}, nil); code != http.StatusNoContent {
			t.Fatalf("move to %s: %d", to, code)
		}
		if got := listReminderIDs(t, e, "?to="+to); !reflect.DeepEqual(got, []int64{a.ID}) {
			t.Errorf("after move to %s = %v", to, got)
		}
		from = to
	}
}

// Moving a name onto itself must not resend a reminder already on its way.
func TestReminderMoveToSameNameKeepsSent(t *testing.T) {
	e := newAPIEnv(t)
	e.create(t, map[string]any{"dir": t.TempDir(), "id": "s1"})
	a := addReminder(t, e, map[string]any{"to": "s1", "body": "a", "due_at": in(time.Hour)})
	msgID, ok, err := e.st.SendReminder(a.ID, "s1")
	if err != nil || !ok {
		t.Fatalf("send: %v %v", ok, err)
	}
	if code := e.call(t, "POST", "/v1/reminders/move", map[string]any{"from": "s1", "to": "s1"}, nil); code != http.StatusNoContent {
		t.Fatalf("move: %d", code)
	}
	got, err := e.st.GetReminder(a.ID)
	if err != nil || got.Status != store.ReminderSent || got.MessageID != msgID {
		t.Errorf("after move = %+v, %v; want still sent with message %d", got, err, msgID)
	}
}
