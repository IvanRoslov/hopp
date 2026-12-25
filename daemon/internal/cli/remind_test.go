package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func reminderBody(id int, to, every, source, status, body string, due time.Time) map[string]any {
	return map[string]any{"id": id, "to": to, "from": "", "body": body, "every": every, "source": source,
		"status": status, "due_at": due.Unix(), "created_at": 1}
}

var reminderDue = time.Date(2030, 1, 7, 10, 0, 0, 0, time.Local)

func fakeReminders(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.on("POST /v1/reminders", 201, reminderBody(7, "me", "", "reminder", "pending", "x", reminderDue))
	return f
}

func TestRemindForms(t *testing.T) {
	f := fakeReminders(t)
	t.Setenv("HOPP_SESSION_ID", "me")

	before := time.Now().Add(48 * time.Hour).Unix()
	out, errOut, code := runCLI(t, f, "remind", "check the build", "--in", "48h")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if out != "#7  2030-01-07 10:00\n" {
		t.Errorf("stdout = %q", out)
	}
	b := f.last(t).Body
	due, _ := b["due_at"].(float64)
	if b["to"] != "me" || b["from"] != "me" || b["body"] != "check the build" || b["every"] != nil ||
		int64(due) < before || int64(due) > time.Now().Add(48*time.Hour).Unix() {
		t.Errorf("--in body = %v", b)
	}

	if _, errOut, code := runCLI(t, f, "remind", "x", "--at", "2030-01-07 10:00", "--to", "other"); code != 0 {
		t.Fatalf("--at: exit %d: %s", code, errOut)
	}
	b = f.last(t).Body
	if b["to"] != "other" || b["from"] != "me" || b["due_at"] != float64(reminderDue.Unix()) {
		t.Errorf("--at body = %v", b)
	}

	if _, errOut, code := runCLI(t, f, "remind", "x", "--every", "mon,thu 10:00"); code != 0 {
		t.Fatalf("--every: exit %d: %s", code, errOut)
	}
	b = f.last(t).Body
	if b["every"] != "mon,thu 10:00" || b["due_at"] != nil {
		t.Errorf("--every body = %v", b)
	}

	out, _, code = runCLI(t, f, "--json", "remind", "x", "--in", "1d")
	var got map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || got["id"] != float64(7) || got["due_at"] != float64(reminderDue.Unix()) {
		t.Errorf("--json = %q (exit %d)", out, code)
	}
}

func TestRemindTextSources(t *testing.T) {
	f := fakeReminders(t)
	file := filepath.Join(t.TempDir(), "r.md")
	if err := os.WriteFile(file, []byte("from a file\n`code` $HOME\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		stdin string
		args  []string
		want  string
	}{
		{"", []string{"-f", file}, "from a file\n`code` $HOME\n"},
		{"from stdin\n", nil, "from stdin\n"},
		{"dashed\n", []string{"-"}, "dashed\n"},
	} {
		args := append([]string{"remind", "--to", "me", "--in", "1h"}, tc.args...)
		if _, errOut, code := runCLIIn(t, f, tc.stdin, args...); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, errOut)
		}
		b := f.last(t).Body
		if b["body"] != tc.want {
			t.Errorf("%v: body = %q, want %q", args, b["body"], tc.want)
		}
		if _, ok := b["from"]; ok {
			t.Errorf("%v: from sent outside a session", args)
		}
	}
}

// Every refusal the CLI can see itself sends nothing, so nothing is stored.
func TestRemindUsageErrors(t *testing.T) {
	f := fakeReminders(t)
	for _, tc := range []struct {
		session string
		args    []string
		say     string
	}{
		{"me", []string{"x", "--in", "0h"}, "positive"},
		{"me", []string{"x", "--in", "soon"}, "bad delay"},
		{"me", []string{"x", "--in", ""}, "bad delay"},
		{"me", []string{"x", "--at", "tomorrow"}, "bad time"},
		{"me", []string{"x", "--every", ""}, "--every"},
		{"me", []string{"x", "--every", "mon 25:00"}, "bad schedule"},
		{"me", []string{"x", "--at", "2020-01-07 10:00"}, "in the past"},
		{"me", []string{"x", "--at", time.Now().Add(-2 * time.Minute).Format("2006-01-02 15:04")}, "in the past"},
		{"me", []string{"x", "--in", "1h", "--to", ""}, "--to"},
		{"me", []string{"x", "--in", "1h", "--to", "  "}, "--to"},
		{"me", []string{"x"}, "exactly one of --in, --at or --every"},
		{"me", []string{"x", "--in", "1h", "--every", "day 10:00"}, "exactly one of --in, --at or --every"},
		{"me", []string{"x", "--in", "1h", "--at", "2030-01-07 10:00"}, "exactly one of --in, --at or --every"},
		{"me", []string{"  \n", "--in", "1h"}, "empty"},
		{"", []string{"x", "--in", "1h"}, "--to"},
		{"me", []string{"two", "words", "--in", "1h"}, "one argument"},
	} {
		t.Setenv("HOPP_SESSION_ID", tc.session)
		_, errOut, code := runCLIIn(t, f, "", append([]string{"remind"}, tc.args...)...)
		if code != 3 || !strings.Contains(errOut, tc.say) {
			t.Errorf("%q: exit %d, %q, want exit 3 saying %q", tc.args, code, errOut, tc.say)
		}
	}
	if got := f.all(); len(got) != 0 {
		t.Errorf("requests sent: %v", got)
	}
}

func TestRemindSaysWhatTheDaemonRefused(t *testing.T) {
	f := newFakeAPI(t)
	f.on("POST /v1/reminders", 404, map[string]any{"error": map[string]any{"code": "session_not_found", "message": "no session or mailbox: ghost"}})
	_, errOut, code := runCLI(t, f, "remind", "x", "--in", "1h", "--to", "ghost")
	if code != 1 || !strings.Contains(errOut, "no session or mailbox: ghost") {
		t.Errorf("exit %d: %q", code, errOut)
	}
}

func TestRemindersList(t *testing.T) {
	f := newFakeAPI(t)
	fromHead := reminderBody(3, "me", "", "reminder", "pending", "retry", reminderDue)
	fromHead["from"], fromHead["attempts"] = "head", 2
	f.on("GET /v1/reminders", 200, map[string]any{"reminders": []any{
		reminderBody(1, "me", "", "reminder", "pending", "first line\nsecond line", reminderDue),
		reminderBody(2, "other", "mon 10:00", "watch", "sent", "look", reminderDue),
		fromHead,
	}})

	for _, tc := range []struct {
		session string
		args    []string
		query   string
	}{
		{"me", []string{"reminders"}, "to=me"},
		{"me", []string{"reminders", "--all"}, ""},
		{"", []string{"reminders"}, ""},
	} {
		t.Setenv("HOPP_SESSION_ID", tc.session)
		out, errOut, code := runCLI(t, f, tc.args...)
		if code != 0 {
			t.Fatalf("%v: exit %d: %s", tc.args, code, errOut)
		}
		if got := f.last(t).Query; got != tc.query {
			t.Errorf("%q %v: query = %q, want %q", tc.session, tc.args, got, tc.query)
		}
		var rows []string
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			rows = append(rows, strings.Join(strings.Fields(line), " "))
		}
		want := []string{
			"ID DUE REPEAT FROM TO STATUS SOURCE TEXT",
			"#1 2030-01-07 10:00 - (terminal) me pending reminder first line",
			"#2 2030-01-07 10:00 mon 10:00 (daemon) other sent watch look",
			"#3 2030-01-07 10:00 - head me pending, 2 failed reminder retry",
		}
		if strings.Join(rows, "\n") != strings.Join(want, "\n") {
			t.Errorf("table =\n%s", out)
		}
	}

	out, _, code := runCLI(t, f, "--json", "reminders")
	if code != 0 || !json.Valid([]byte(out)) || !strings.Contains(out, "second line") {
		t.Errorf("--json = %q (exit %d)", out, code)
	}
}

func TestRemindersCancel(t *testing.T) {
	f := newFakeAPI(t)
	f.on("POST /v1/reminders/3/cancel", 200, reminderBody(3, "me", "", "reminder", "cancelled", "x", reminderDue))
	f.on("POST /v1/reminders/4/cancel", 200, reminderBody(4, "me", "", "reminder", "cancelled", "x", reminderDue))
	out, errOut, code := runCLI(t, f, "reminders", "cancel", "#3", "4")
	if code != 0 || out != "3\n4\n" {
		t.Fatalf("exit %d, %q: %s", code, out, errOut)
	}
	n := len(f.all())
	for _, args := range [][]string{{"reminders", "cancel"}, {"reminders", "cancel", "3", "x"}} {
		if _, _, code := runCLI(t, f, args...); code != 3 {
			t.Errorf("%v: exit %d, want 3", args, code)
		}
	}
	if len(f.all()) != n {
		t.Error("a refused cancel reached the daemon")
	}
}
