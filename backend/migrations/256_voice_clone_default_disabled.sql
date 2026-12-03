SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '15s';

-- Cloning is off unless an organization has a policy with total_slots > 0. The
-- shared-pool fallback for organizations without a policy is removed in code, and
-- this migration gives every existing organization an explicit starting policy.
-- It is written to be replayed: rerunning it changes nothing.

-- retired_reason says why a speaker can never be trained again (retired_at is the
-- time). last_synced_at is when remaining_trainings was last confirmed with the
-- supplier; a speaker that was never confirmed has NULL remaining_trainings and
-- is not offered for cloning.
ALTER TABLE organization_voice_speaker_slots
    ADD COLUMN IF NOT EXISTS retired_reason VARCHAR(32) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS last_synced_at TIMESTAMPTZ;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'organization_voice_slots_retired_reason_check') THEN
        ALTER TABLE organization_voice_speaker_slots
            ADD CONSTRAINT organization_voice_slots_retired_reason_check CHECK (
                retired_reason IN ('', 'trainings_exhausted', 'supplier_activated', 'external_trained', 'manual_retired', 'legacy_unknown')
            );
    END IF;
END $$;

-- A held speaker always belongs to its holder.
UPDATE organization_voice_speaker_slots s
SET allocated_user_id = a.user_id
FROM organization_voice_assets a
WHERE s.asset_id = a.id AND s.allocated_user_id IS DISTINCT FROM a.user_id;

-- Organizations that hold speakers but have no policy keep working: managed, with
-- exactly what they hold. They stop drawing on shared inventory.
INSERT INTO organization_voice_slot_policies (user_id, managed, total_slots, version)
SELECT a.user_id, TRUE, COUNT(*), 1
FROM organization_voice_speaker_slots s
JOIN organization_voice_assets a ON a.id = s.asset_id
WHERE NOT EXISTS (SELECT 1 FROM organization_voice_slot_policies p WHERE p.user_id = a.user_id)
GROUP BY a.user_id
ON CONFLICT (user_id) DO NOTHING;

-- Every other organization starts disabled. Existing policies are never touched.
INSERT INTO organization_voice_slot_policies (user_id, managed, total_slots, version)
SELECT u.id, TRUE, 0, 1
FROM users u
WHERE u.account_type = 'organization_service' AND u.deleted_at IS NULL
ON CONFLICT (user_id) DO NOTHING;

-- A free speaker with no trainings left is retired, as deleting its voice now does.
UPDATE organization_voice_speaker_slots
SET retired_at = COALESCE(retired_at, NOW()),
    retired_reason = CASE WHEN retired_reason = '' THEN 'trainings_exhausted' ELSE retired_reason END
WHERE asset_id IS NULL AND remaining_trainings = 0 AND (retired_at IS NULL OR retired_reason = '');

-- Speakers retired before reasons were recorded.
UPDATE organization_voice_speaker_slots
SET retired_reason = CASE WHEN remaining_trainings = 0 THEN 'trainings_exhausted' ELSE 'legacy_unknown' END
WHERE retired_at IS NOT NULL AND retired_reason = '';
