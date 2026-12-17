-- Per-group Codex mode filters. When enabled, the gateway keeps accepting
-- Codex Ultra / Persistent requests but forwards them as ordinary requests:
-- Ultra loses its proactive sub-agent instruction (effort stays xhigh) and
-- Persistent loses its persistent-mode instructions (effort becomes medium);
-- either effort is lowered to the group's reasoning ceiling when that is lower.
-- Existing groups keep the previous behaviour (both filters off).
ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS codex_filter_ultra BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS codex_filter_persistent BOOLEAN NOT NULL DEFAULT FALSE;
