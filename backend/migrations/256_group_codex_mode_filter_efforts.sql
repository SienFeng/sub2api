-- Forward efforts for the per-group Codex mode filters (migration 255).
-- When a filter is on, Ultra / Persistent requests are forwarded at the effort
-- chosen here (low, medium, high, xhigh or max), lowered to the group's
-- reasoning ceiling when that is lower. Empty keeps the previous defaults:
-- xhigh for Ultra and medium for Persistent.
ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS codex_filter_ultra_effort VARCHAR(20) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS codex_filter_persistent_effort VARCHAR(20) NOT NULL DEFAULT '';
