-- The session or mailbox that hears when this session stalls or dies ('' =
-- nobody), and what it was last told ('' = nothing since the session last
-- worked). No foreign key: the watcher may be a mailbox name, and may go first.
ALTER TABLE sessions ADD COLUMN watcher TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN watch_reported TEXT NOT NULL DEFAULT '';
