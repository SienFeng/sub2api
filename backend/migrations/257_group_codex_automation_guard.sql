-- Per-group Codex controls against unattended runs. None of them rejects a
-- request or answers with text of its own.
--   codex_filter_goal         /goal continuation turns are rewritten into an
--                             ordinary request and forwarded at
--                             codex_filter_goal_effort; on the second automatic
--                             turn after a human action the gateway answers
--                             with a goals.update_goal {"status":"paused"} call
--                             so the client stops starting new turns
--   codex_filter_goal_effort  low, medium, high, xhigh or max, lowered to the
--                             group's reasoning ceiling; empty means medium
--   codex_exec_serial         codex exec requests of one API key are forwarded
--                             one at a time
--   codex_subagent_serial     sub-agent requests of one conversation are
--                             forwarded one at a time
-- Existing groups keep the previous behaviour (everything off).
ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS codex_filter_goal BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS codex_filter_goal_effort VARCHAR(20) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS codex_exec_serial BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS codex_subagent_serial BOOLEAN NOT NULL DEFAULT FALSE;
