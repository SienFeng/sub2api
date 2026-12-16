ALTER TABLE users
    ADD COLUMN IF NOT EXISTS disabled_reason VARCHAR(50) NOT NULL DEFAULT '';

COMMENT ON COLUMN users.disabled_reason IS
    'Why the system disabled the user (e.g. cyber_policy); empty when active or disabled manually';
