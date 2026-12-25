package heartbeat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/IvanRoslov/hopp/internal/activity"
	"github.com/IvanRoslov/hopp/internal/queue"
	"github.com/IvanRoslov/hopp/internal/remind"
	"github.com/IvanRoslov/hopp/internal/store"
)

// reminderInterval is how often due reminders are looked for. It is its own
// ticker because the summary interval is too coarse for a set time.
const reminderInterval = 30 * time.Second

// maxRetryPause bounds the pause before a failed reminder is sent again.
const maxRetryPause = 24 * time.Hour

// TickReminders runs a single pass over the reminders: first it settles the
// ones whose message is on its way, then it hands out the due ones. A reminder
// stays in the store until it is known to have arrived, so nothing here needs
// to survive a restart.
func (h *Heartbeat) TickReminders(ctx context.Context) error {
	sent, err := h.st.SentReminders()
	if err != nil {
		return fmt.Errorf("list sent reminders: %w", err)
	}
	for _, r := range sent {
		if err := h.settleReminder(r); err != nil {
			slog.Error("heartbeat: settle reminder", "reminder", r.ID, "error", err)
		}
	}

	due, err := h.st.DueReminders(h.nowFunc().Unix())
	if err != nil {
		return fmt.Errorf("list due reminders: %w", err)
	}
	for _, r := range due {
		if err := h.sendReminder(r); err != nil {
			slog.Error("heartbeat: send reminder", "reminder", r.ID, "to", r.To, "error", err)
		}
	}
	return nil
}

// settleReminder finishes a sent reminder whose message was delivered, and makes
// one whose message failed or no longer exists due again after a pause: a second
// copy is better than none, and says that it may be one unless the first surely
// did not arrive. Any other status is still on its way, accepted included: the
// queue can yet requeue or fail such a message.
func (h *Heartbeat) settleReminder(r store.Reminder) error {
	m, err := h.st.GetMessage(r.MessageID)
	if errors.Is(err, store.ErrNotFound) {
		return h.retryReminder(r, true)
	}
	if err != nil {
		return fmt.Errorf("get message: %w", err)
	}
	switch m.Status {
	case "delivered":
		return h.st.FinishReminder(r.ID, h.nextDue(r))
	case "failed":
		return h.retryReminder(r, !queue.NeverHandedOver(m))
	}
	return nil
}

// retryReminder puts a reminder whose message was lost back to wait out its
// pause.
func (h *Heartbeat) retryReminder(r store.Reminder, maybeReceived bool) error {
	return h.st.RetryReminder(r.ID, h.nowFunc().Add(retryPause(r.Attempts)).Unix(), maybeReceived)
}

// retryPause is how long to wait after a failure that follows attempts earlier
// ones: a minute, doubling, so that a recipient that cannot take the message is
// not sent one on every pass.
func retryPause(attempts int) time.Duration {
	pause := time.Minute
	// Stopping at the bound keeps any count from overflowing.
	for i := 0; i < attempts && pause < maxRetryPause; i++ {
		pause *= 2
	}
	return min(pause, maxRetryPause)
}

// sendReminder hands a due reminder to its recipient if there is a way to do
// it now. Otherwise it stays pending for a later pass.
func (h *Heartbeat) sendReminder(r store.Reminder) error {
	s, err := h.st.GetSession(r.To)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("get session: %w", err)
	}
	if err != nil || !liveSession(s) {
		// Nobody is there to type to: a mailbox keeps it until it is read.
		has, err := h.st.HasMailbox(r.To)
		if err != nil || !has {
			return err
		}
		_, err = h.st.MailReminder(r.ID, r.To, h.nextDue(r))
		return err
	}

	// A working session is not interrupted. A blocked one or a dead pane takes
	// no text: the queue would fail the message and lengthen the pause. Behind
	// an open dialog the text could not be confirmed, and would be sent twice.
	if state, known := h.getActivity(r.To); known {
		switch state {
		case activity.Active, activity.Blocked, activity.WaitingInput, activity.Exited:
			return nil
		}
	}

	_, ok, err := h.st.SendReminder(r.ID, r.To)
	if err != nil || !ok {
		return err
	}
	h.announce(r.To)
	return nil
}

// nextDue is when a repeating reminder falls due again, or 0 for a one-time
// one. It counts from now, so repeats missed while the recipient was away
// arrive as one. A schedule that cannot be read counts as one-time: the
// reminder still arrives, and does not come back on every pass.
func (h *Heartbeat) nextDue(r store.Reminder) int64 {
	if r.Every == "" {
		return 0
	}
	every, err := remind.ParseEvery(r.Every)
	if err != nil {
		slog.Error("heartbeat: reminder will not repeat", "reminder", r.ID, "error", err)
		return 0
	}
	return every.Next(h.nowFunc()).Unix()
}
