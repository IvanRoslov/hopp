package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Reminder statuses. A sent reminder has a queued message that has not yet
// reached the recipient; it is finished or retried when the message's fate is
// known.
const (
	ReminderPending   = "pending"
	ReminderSent      = "sent"
	ReminderDone      = "done"
	ReminderCancelled = "cancelled"
)

// Reminder sources: one set by a session or the human, and a notice the daemon
// writes for a session's watcher.
const (
	ReminderSet   = "reminder"
	ReminderWatch = "watch"
)

// The kinds of trouble a session's watcher is told of. The first two are ways
// to die.
const (
	WatchErrored = "errored"
	WatchExited  = "exited"
	WatchStalled = "stalled"
)

// MaxPendingReminders bounds the pending reminders of one recipient, against
// an agent that sets them in a loop. A retry or a move may take a recipient
// past it on purpose: losing a reminder is worse, and the limit only guards
// against an agent that keeps adding.
const MaxPendingReminders = 50

// ErrTooManyReminders means the recipient already has MaxPendingReminders.
var ErrTooManyReminders = errors.New("too many pending reminders")

// Reminder is a text to hand to session or mailbox To when it falls due.
type Reminder struct {
	ID        int64
	To        string
	From      string // empty = a terminal, or the daemon for a watch notice
	Body      string
	Every     string // repeat schedule; empty = one-time
	Source    string
	Status    string
	DueAt     int64
	MessageID int64 // the queued message while Status is ReminderSent
	Attempts  int   // failed sends of the current occurrence
	// MaybeReceived means an earlier message of the current occurrence may
	// have reached the recipient, so the next one says so.
	MaybeReceived bool
	LetterID      int64 // the last mailbox letter made of this reminder
	CreatedAt     int64
}

// Text is what the recipient reads. A reminder says who set it and when,
// because it may arrive long after the conversation that wrote it. All of that
// stands before the body, so that a body cannot pass for it.
func (r Reminder) Text() string {
	prefix := "[hopp] "
	if r.MaybeReceived {
		prefix += "You may have received this already: check whether it is done before you act. "
	}
	if r.Source == ReminderWatch {
		return prefix + r.Body
	}
	set := "set by " + r.From
	switch r.From {
	case "":
		set = "set from a terminal"
	case r.To:
		set = "set by you"
	}
	return fmt.Sprintf("%sReminder #%d, %s on %s: %s", prefix, r.ID, set, time.Unix(r.CreatedAt, 0).Format("2006-01-02 15:04"), r.Body)
}

const reminderColumns = `id, to_session, from_session, body, every, source, status, due_at, message_id, attempts, maybe_received, letter_id, created_at`

// AddReminder stores a new pending reminder and returns its id. Source
// defaults to ReminderSet. ErrTooManyReminders when the recipient is at
// MaxPendingReminders; watch notices are neither limited nor counted.
func (s *Store) AddReminder(r Reminder) (int64, error) {
	if r.Source == "" {
		r.Source = ReminderSet
	}
	if r.CreatedAt == 0 {
		r.CreatedAt = time.Now().Unix()
	}
	// The limit is checked by the inserting statement itself, so concurrent
	// writers cannot slip past it.
	res, err := s.db.Exec(
		`INSERT INTO reminders (to_session, from_session, body, every, source, status, due_at, created_at)
		 SELECT ?, ?, ?, ?, ?, ?, ?, ?
		 WHERE ? = ? OR (SELECT count(*) FROM reminders WHERE to_session = ? AND status = ? AND source = ?) < ?`,
		r.To, r.From, r.Body, r.Every, r.Source, ReminderPending, r.DueAt, r.CreatedAt,
		r.Source, ReminderWatch, r.To, ReminderPending, ReminderSet, MaxPendingReminders,
	)
	if err != nil {
		return 0, fmt.Errorf("insert reminder: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("insert reminder rows affected: %w", err)
	}
	if n == 0 {
		return 0, ErrTooManyReminders
	}
	return res.LastInsertId()
}

// GetReminder returns one reminder, or ErrNotFound.
func (s *Store) GetReminder(id int64) (Reminder, error) {
	return scanReminder(s.db.QueryRow(`SELECT `+reminderColumns+` FROM reminders WHERE id = ?`, id))
}

// ListReminders returns the reminders for to (empty = everyone), soonest
// first. Without all, only the open ones: pending and sent.
func (s *Store) ListReminders(to string, all bool) ([]Reminder, error) {
	return s.queryReminders(`(? = '' OR to_session = ?) AND (? OR status IN (?, ?))`,
		to, to, all, ReminderPending, ReminderSent)
}

// DueReminders returns the pending reminders due at now or earlier.
func (s *Store) DueReminders(now int64) ([]Reminder, error) {
	return s.queryReminders(`status = ? AND due_at <= ?`, ReminderPending, now)
}

// SentReminders returns the reminders whose message is still on its way.
func (s *Store) SentReminders() ([]Reminder, error) {
	return s.queryReminders(`status = ?`, ReminderSent)
}

func (s *Store) queryReminders(where string, args ...any) ([]Reminder, error) {
	rows, err := s.db.Query(`SELECT `+reminderColumns+` FROM reminders WHERE `+where+` ORDER BY due_at, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("query reminders: %w", err)
	}
	defer rows.Close()
	var out []Reminder
	for rows.Next() {
		r, err := scanReminder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// takeReminder moves a pending reminder addressed to to to sent and returns
// it; ok is false when it is no longer pending or has moved to another name, so
// that the caller never acts on a recipient it did not check. It is the first
// statement of its transaction, so the write lock is taken at once (see
// NextUnreadInboxMessage).
func takeReminder(tx *sql.Tx, id int64, to string) (Reminder, bool, error) {
	r, err := scanReminder(tx.QueryRow(
		`UPDATE reminders SET status = ? WHERE id = ? AND to_session = ? AND status = ? RETURNING `+reminderColumns,
		ReminderSent, id, to, ReminderPending))
	if errors.Is(err, ErrNotFound) {
		return Reminder{}, false, nil
	}
	if err != nil {
		return Reminder{}, false, fmt.Errorf("take reminder: %w", err)
	}
	return r, true, nil
}

// SendReminder queues the reminder's message and marks the reminder sent, in
// one transaction, so a restart can neither lose it nor send it twice. ok is
// false when the reminder is no longer pending for to.
func (s *Store) SendReminder(id int64, to string) (msgID int64, ok bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op if committed
	r, ok, err := takeReminder(tx, id, to)
	if !ok {
		return 0, false, err
	}
	// from_session stays NULL: the message comes from the daemon.
	res, err := tx.Exec(`INSERT INTO messages (to_session, body, status, created_at) VALUES (?, ?, 'queued', ?)`,
		r.To, r.Text(), time.Now().Unix())
	if err != nil {
		return 0, false, fmt.Errorf("insert reminder message: %w", err)
	}
	if msgID, err = res.LastInsertId(); err != nil {
		return 0, false, fmt.Errorf("reminder message id: %w", err)
	}
	if _, err := tx.Exec(`UPDATE reminders SET message_id = ? WHERE id = ?`, msgID, id); err != nil {
		return 0, false, fmt.Errorf("record reminder message: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("commit: %w", err)
	}
	return msgID, true, nil
}

// MailReminder puts the reminder into its recipient's mailbox and finishes it
// as FinishReminder does, in one transaction. Mail waits until it is read, so
// there is no delivery to confirm. While the last letter of the reminder is
// still unread there, it adds no second one. ok is false when the reminder is no
// longer pending for to.
func (s *Store) MailReminder(id int64, to string, nextDue int64) (ok bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op if committed
	r, ok, err := takeReminder(tx, id, to)
	if !ok {
		return false, err
	}
	var unread bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM mailbox_messages WHERE id = ? AND mailbox = ? AND status = ?)`,
		r.LetterID, r.To, InboxUnread).Scan(&unread); err != nil {
		return false, fmt.Errorf("look for the last letter: %w", err)
	}
	if !unread {
		if _, err := tx.Exec(`INSERT INTO mailbox_messages (mailbox, body, status, created_at) VALUES (?, ?, ?, ?)`,
			r.To, r.Text(), InboxUnread, time.Now().Unix()); err != nil {
			return false, fmt.Errorf("mail reminder: %w", err)
		}
		if _, err := tx.Exec(`UPDATE reminders SET letter_id = last_insert_rowid() WHERE id = ?`, id); err != nil {
			return false, fmt.Errorf("record reminder letter: %w", err)
		}
	}
	if err := finishReminder(tx, id, nextDue); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// FinishReminder closes a sent reminder, or with a nextDue puts a repeating
// one back to wait for it with no attempts counted and no mark. It changes nothing when the
// reminder is no longer sent, so one cancelled or moved in the meantime stays as
// it is.
func (s *Store) FinishReminder(id, nextDue int64) error {
	return finishReminder(s.db, id, nextDue)
}

func finishReminder(db interface {
	Exec(string, ...any) (sql.Result, error)
}, id, nextDue int64) error {
	status := ReminderDone
	if nextDue != 0 {
		status = ReminderPending
	}
	// A done reminder keeps the state of its last occurrence as its record.
	_, err := db.Exec(
		`UPDATE reminders SET status = ?,
		   due_at = CASE WHEN ? = 0 THEN due_at ELSE ? END,
		   message_id = CASE WHEN ? = 0 THEN message_id ELSE 0 END,
		   attempts = CASE WHEN ? = 0 THEN attempts ELSE 0 END,
		   maybe_received = CASE WHEN ? = 0 THEN maybe_received ELSE 0 END
		 WHERE id = ? AND status = ?`,
		status, nextDue, nextDue, nextDue, nextDue, nextDue, id, ReminderSent)
	if err != nil {
		return fmt.Errorf("finish reminder: %w", err)
	}
	return nil
}

// RetryReminder makes a sent reminder due again at dueAt, after its message
// failed, and counts the attempt. With maybeReceived the occurrence is marked;
// without it an earlier mark stays. It changes nothing when the reminder is no
// longer sent.
func (s *Store) RetryReminder(id, dueAt int64, maybeReceived bool) error {
	if _, err := s.db.Exec(`UPDATE reminders SET status = ?, due_at = ?, message_id = 0, attempts = attempts + 1,
		   maybe_received = maybe_received OR ? WHERE id = ? AND status = ?`,
		ReminderPending, dueAt, maybeReceived, id, ReminderSent); err != nil {
		return fmt.Errorf("retry reminder: %w", err)
	}
	return nil
}

// CancelReminder cancels an open reminder. ErrNotFound when unknown;
// cancelling a finished or cancelled one changes nothing.
func (s *Store) CancelReminder(id int64) error {
	res, err := s.db.Exec(`UPDATE reminders SET status = ? WHERE id = ? AND status IN (?, ?)`,
		ReminderCancelled, id, ReminderPending, ReminderSent)
	if err != nil {
		return fmt.Errorf("cancel reminder: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err
	}
	_, err = s.GetReminder(id)
	return err
}

// MoveReminders hands over to to what from, renamed to it, still waits for: its
// open reminders, and the sessions it watches, in one transaction. A sent
// reminder goes back to pending, marked: its message is addressed to the old
// name and may still arrive. The open reminders it set, for itself or for
// others, name it by its new name.
func (s *Store) MoveReminders(from, to string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op if committed
	if _, err := tx.Exec(`UPDATE reminders SET to_session = ?, maybe_received = maybe_received OR status = ?, status = ?, message_id = 0
		 WHERE to_session = ? AND status IN (?, ?)`,
		to, ReminderSent, ReminderPending, from, ReminderPending, ReminderSent); err != nil {
		return fmt.Errorf("move reminders: %w", err)
	}
	if _, err := tx.Exec(`UPDATE reminders SET from_session = ? WHERE from_session = ? AND status IN (?, ?)`,
		to, from, ReminderPending, ReminderSent); err != nil {
		return fmt.Errorf("rename the setter: %w", err)
	}
	if _, err := tx.Exec(`UPDATE sessions SET watcher = ? WHERE watcher = ?`, to, from); err != nil {
		return fmt.Errorf("move watched sessions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// ReportToWatcher leaves the session's watcher a notice due now and records
// kind as reported, in one transaction, so a crash can neither repeat nor drop
// it. It does nothing when the watcher already knows: a death is news after a
// stall, but nothing is news after a death. Nor does it when the session is gone
// or has no watcher.
func (s *Store) ReportToWatcher(sessionID, kind, body string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op if committed
	var watcher string
	err = tx.QueryRow(`UPDATE sessions SET watch_reported = ?
		 WHERE id = ? AND watcher <> '' AND (watch_reported = '' OR (watch_reported = ? AND ? <> ?))
		 RETURNING watcher`,
		kind, sessionID, WatchStalled, kind, WatchStalled).Scan(&watcher)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("record watch report: %w", err)
	}
	now := time.Now().Unix()
	if _, err := tx.Exec(`INSERT INTO reminders (to_session, body, source, status, due_at, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		watcher, body, ReminderWatch, ReminderPending, now, now); err != nil {
		return fmt.Errorf("insert watch notice: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// ClearWatchReport ends the reported episode, so the watcher hears of the next
// one.
func (s *Store) ClearWatchReport(sessionID string) error {
	if _, err := s.db.Exec(`UPDATE sessions SET watch_reported = '' WHERE id = ?`, sessionID); err != nil {
		return fmt.Errorf("clear watch report: %w", err)
	}
	return nil
}

func scanReminder(row interface{ Scan(...any) error }) (Reminder, error) {
	var r Reminder
	err := row.Scan(&r.ID, &r.To, &r.From, &r.Body, &r.Every, &r.Source, &r.Status, &r.DueAt, &r.MessageID, &r.Attempts, &r.MaybeReceived, &r.LetterID, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Reminder{}, ErrNotFound
	}
	if err != nil {
		return Reminder{}, fmt.Errorf("scan reminder: %w", err)
	}
	return r, nil
}
