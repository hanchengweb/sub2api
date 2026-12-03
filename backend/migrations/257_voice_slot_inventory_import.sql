SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '15s';

-- Speakers can now enter the inventory through the admin import instead of an
-- account's voice_clone_speaker_ids list. imported_at marks a speaker whose
-- inventory entry is the row itself; such a speaker is offered to the routes of
-- its account and is unreserved until an operator assigns it.
ALTER TABLE organization_voice_speaker_slots
    ADD COLUMN IF NOT EXISTS imported_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS organization_voice_slots_imported
    ON organization_voice_speaker_slots(account_id) WHERE imported_at IS NOT NULL;

-- A change is either an absolute total (set) or a number of slots added to what
-- the organization already has (assign). Existing rows are all absolute.
ALTER TABLE organization_voice_slot_changes
    ADD COLUMN IF NOT EXISTS kind VARCHAR(12) NOT NULL DEFAULT 'set';

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'organization_voice_slot_changes_kind_check') THEN
        ALTER TABLE organization_voice_slot_changes
            ADD CONSTRAINT organization_voice_slot_changes_kind_check CHECK (kind IN ('set', 'assign'));
    END IF;
END $$;

-- One row per import request. Speakers are recorded only as masked references.
CREATE TABLE IF NOT EXISTS organization_voice_slot_imports (
    request_id UUID PRIMARY KEY,
    digest CHAR(64) NOT NULL,
    actor_user_id BIGINT NOT NULL CHECK (actor_user_id > 0),
    account_id BIGINT NOT NULL,
    reason VARCHAR(500) NOT NULL,
    submitted INTEGER NOT NULL CHECK (submitted >= 0),
    imported INTEGER NOT NULL CHECK (imported >= 0),
    receipt JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS organization_voice_slot_imports_created ON organization_voice_slot_imports(created_at);
