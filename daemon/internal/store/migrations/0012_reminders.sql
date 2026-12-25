-- Reminders: a text to hand to a session at a due time, once or on a repeating
-- schedule. No foreign keys: the recipient may be a mailbox name with no live
-- session, and the sender may be gone by the time the reminder is due.
CREATE TABLE reminders (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  to_session     TEXT NOT NULL,
  from_session   TEXT NOT NULL DEFAULT '',   -- '' for a terminal, or the daemon's own watch notice
  body           TEXT NOT NULL,
  every          TEXT NOT NULL DEFAULT '',   -- the repeat schedule; '' = one-time
  source         TEXT NOT NULL CHECK (source IN ('reminder','watch')),
  status         TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','sent','done','cancelled')),
  due_at         INTEGER NOT NULL,
  message_id     INTEGER NOT NULL DEFAULT 0, -- the queued message while status is 'sent'
  attempts       INTEGER NOT NULL DEFAULT 0, -- failed sends of the current occurrence
  maybe_received INTEGER NOT NULL DEFAULT 0, -- 1 = an earlier message of this occurrence may have arrived
  letter_id      INTEGER NOT NULL DEFAULT 0, -- the last mailbox letter made of this reminder
  created_at     INTEGER NOT NULL
);
CREATE INDEX idx_reminders_due ON reminders(status, due_at);
