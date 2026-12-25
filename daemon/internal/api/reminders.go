package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/IvanRoslov/hopp/internal/remind"
	"github.com/IvanRoslov/hopp/internal/store"
)

// dueTolerance is how far in the past a new reminder's time may lie: the
// caller computed it before the call, and the call may have been slow.
const dueTolerance = 60 * time.Second

// reminderResponse is the JSON shape of a reminder.
type reminderResponse struct {
	ID        int64  `json:"id"`
	To        string `json:"to"`
	From      string `json:"from"`
	Body      string `json:"body"`
	Every     string `json:"every"`
	Source    string `json:"source"`
	Status    string `json:"status"`
	DueAt     int64  `json:"due_at"`
	Attempts  int    `json:"attempts"` // failed sends of the current occurrence
	CreatedAt int64  `json:"created_at"`
}

func toReminderResponse(r store.Reminder) reminderResponse {
	return reminderResponse{ID: r.ID, To: r.To, From: r.From, Body: r.Body, Every: r.Every, Source: r.Source,
		Status: r.Status, DueAt: r.DueAt, Attempts: r.Attempts, CreatedAt: r.CreatedAt}
}

// registerReminderRoutes serves reminders; the heartbeat delivers them. The
// API creates only reminders of source "reminder": watch notices are the
// daemon's own.
func registerReminderRoutes(mux *http.ServeMux, d Deps) {
	mux.HandleFunc("POST /v1/reminders", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			From  string `json:"from"`
			To    string `json:"to"`
			Body  string `json:"body"`
			DueAt *int64 `json:"due_at"`
			Every string `json:"every"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
			return
		}
		if strings.TrimSpace(req.Body) == "" {
			writeErr(w, http.StatusBadRequest, "bad_request", "body must not be empty")
			return
		}
		if (req.DueAt == nil) == (req.Every == "") {
			writeErr(w, http.StatusBadRequest, "bad_request", "give exactly one of due_at and every")
			return
		}
		rem := store.Reminder{To: req.To, From: req.From, Body: req.Body, Every: req.Every}
		now := time.Now()
		if req.Every != "" {
			every, err := remind.ParseEvery(req.Every)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
				return
			}
			rem.DueAt = every.Next(now).Unix()
		} else {
			if *req.DueAt <= now.Add(-dueTolerance).Unix() {
				writeErr(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("the time %s is in the past",
					time.Unix(*req.DueAt, 0).Format("2006-01-02 15:04")))
				return
			}
			rem.DueAt = *req.DueAt
		}
		if req.To == "" {
			writeErr(w, http.StatusBadRequest, "bad_request", "to must name a session or a mailbox")
			return
		}
		if !checkRecipient(w, d, req.To) {
			return
		}
		if req.From != "" {
			if _, err := d.Store.GetSession(req.From); errors.Is(err, store.ErrNotFound) {
				writeErr(w, http.StatusBadRequest, "bad_request", "from session not found: "+req.From)
				return
			} else if err != nil {
				writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
				return
			}
		}

		id, err := d.Store.AddReminder(rem)
		if errors.Is(err, store.ErrTooManyReminders) {
			writeErr(w, http.StatusConflict, "too_many_reminders",
				fmt.Sprintf("%s already has %d pending reminders; cancel some first", req.To, store.MaxPendingReminders))
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		rem, err = d.Store.GetReminder(id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		if d.Bus != nil {
			d.Bus.Publish("reminder.added", rem.From, map[string]any{"id": rem.ID})
		}
		writeJSON(w, http.StatusCreated, toReminderResponse(rem))
	})

	// GET lists the open reminders, soonest first; all=true adds the done and
	// cancelled ones.
	mux.HandleFunc("GET /v1/reminders", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		all := false
		if v := q.Get("all"); v != "" {
			var err error
			if all, err = strconv.ParseBool(v); err != nil {
				writeErr(w, http.StatusBadRequest, "bad_request", "all must be true or false")
				return
			}
		}
		list, err := d.Store.ListReminders(q.Get("to"), all)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		out := make([]reminderResponse, 0, len(list))
		for _, rem := range list {
			out = append(out, toReminderResponse(rem))
		}
		writeJSON(w, http.StatusOK, map[string]any{"reminders": out})
	})

	mux.HandleFunc("POST /v1/reminders/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			err = store.ErrNotFound
		} else {
			err = d.Store.CancelReminder(id)
		}
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "reminder_not_found", "reminder not found: "+r.PathValue("id"))
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		rem, err := d.Store.GetReminder(id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, toReminderResponse(rem))
	})

	// POST .../move hands the open reminders of one name, those it set and the
	// sessions it watches over to another, for a session that was renamed. The old name
	// need not exist any more.
	mux.HandleFunc("POST /v1/reminders/move", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			From string `json:"from"`
			To   string `json:"to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
			return
		}
		if req.From == "" || req.To == "" {
			writeErr(w, http.StatusBadRequest, "bad_request", "from and to must not be empty")
			return
		}
		if !checkRecipient(w, d, req.To) {
			return
		}
		// Onto its own name there is nothing to move, and moving would put a
		// sent reminder back to pending, to be sent twice.
		if req.From != req.To {
			if err := d.Store.MoveReminders(req.From, req.To); err != nil {
				writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// checkRecipient reports whether to is a session, in any state, or a mailbox.
// When it is neither it writes the error and returns false.
func checkRecipient(w http.ResponseWriter, d Deps, to string) bool {
	_, err := d.Store.GetSession(to)
	if err == nil {
		return true
	}
	isBox := false
	if errors.Is(err, store.ErrNotFound) {
		isBox, err = d.Store.HasMailbox(to)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return false
	}
	if !isBox {
		writeErr(w, http.StatusNotFound, "session_not_found", "no session or mailbox of that name: "+to)
	}
	return isBox
}
