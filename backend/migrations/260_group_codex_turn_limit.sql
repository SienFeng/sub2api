-- Per-group Codex controls. Neither rejects a request or answers with text of
-- its own.
--   codex_turn_limit            once a turn has run for codex_turn_limit_minutes
--                               since the last human action, requests are
--                               forwarded at codex_turn_limit_effort with a
--                               request to summarise and end the turn, worded
--                               more firmly if the turn still goes on
--   codex_turn_limit_minutes    5 to 1440
--   codex_turn_limit_effort     low, medium, high, xhigh or max, lowered to the
--                               group's reasoning ceiling; empty means low
--   codex_disable_computer_use  computer and browser control tools are removed
--                               from forwarded requests
-- Existing groups keep the previous behaviour (everything off).
ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS codex_turn_limit BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS codex_turn_limit_minutes INTEGER NOT NULL DEFAULT 30,
    ADD COLUMN IF NOT EXISTS codex_turn_limit_effort VARCHAR(20) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS codex_disable_computer_use BOOLEAN NOT NULL DEFAULT FALSE;
