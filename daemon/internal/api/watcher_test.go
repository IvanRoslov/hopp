package api

import (
	"net/http"
	"testing"
)

func TestCreateSessionWatcher(t *testing.T) {
	e := newAPIEnv(t)
	dir := t.TempDir()
	var out struct {
		Watcher string `json:"watcher"`
	}
	if code := e.call(t, "POST", "/v1/sessions", map[string]any{"dir": dir, "id": "head"}, &out); code != http.StatusCreated || out.Watcher != "" {
		t.Fatalf("create head: %d, watcher %q", code, out.Watcher)
	}
	if code := e.call(t, "POST", "/v1/sessions", map[string]any{"dir": dir, "id": "orch", "watcher": "head"}, &out); code != http.StatusCreated || out.Watcher != "head" {
		t.Fatalf("create orch: %d, watcher %q", code, out.Watcher)
	}
	out.Watcher = ""
	if code := e.call(t, "GET", "/v1/sessions/orch", nil, &out); code != http.StatusOK || out.Watcher != "head" {
		t.Errorf("get orch: %d, watcher %q", code, out.Watcher)
	}
	code, ecode := sessErrCode(t, e, "POST", "/v1/sessions", map[string]any{"dir": dir, "id": "x", "watcher": "ghost"})
	if code != http.StatusBadRequest || ecode != "watcher_unknown" {
		t.Errorf("unknown watcher: %d %q, want 400 watcher_unknown", code, ecode)
	}
}

// A renamed agent keeps watching the sessions it started.
func TestMoveRemindersMovesTheWatcher(t *testing.T) {
	e := newAPIEnv(t)
	dir := t.TempDir()
	for _, body := range []map[string]any{
		{"dir": dir, "id": "old"}, {"dir": dir, "id": "new"}, {"dir": dir, "id": "orch", "watcher": "old"},
	} {
		e.create(t, body)
	}
	if code := e.call(t, "POST", "/v1/reminders/move", map[string]any{"from": "old", "to": "new"}, nil); code != http.StatusNoContent {
		t.Fatalf("move: %d", code)
	}
	var out struct {
		Watcher string `json:"watcher"`
	}
	if code := e.call(t, "GET", "/v1/sessions/orch", nil, &out); code != http.StatusOK || out.Watcher != "new" {
		t.Errorf("get orch: %d, watcher %q, want new", code, out.Watcher)
	}
}
