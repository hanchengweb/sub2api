# Official voice and 3D tasks (test candidate)

This slice adds prepaid organization media allowances. `audio_characters` counts
Unicode code points of trimmed input (including internal punctuation/spaces).
`model3d_tasks` counts fixed standard-profile Tripo jobs. These packages do not
deduct standard Tokens. The platform pays the supplier from its official account;
`text_words` and `credits_consumed` are separate cost receipts. An unconfigured
organization cannot generate, and a configured organization without a grant for
the requested kind has zero allowance. Existing image/video and Edge `speech-v1`
contracts are preserved, including the digest of historical grant requests.

## Configuration and authorization

The feature is off unless `WXM_OFFICIAL_MEDIA_ENABLED=true`. Do not enable it in
production as part of this test-only change. Use new test-only supplier accounts
and organization service keys; never copy production credentials or databases.

New image-to-3D submissions additionally require
`WXM_MODEL3D_IMAGE_ENABLED=true`; this independent gate defaults to closed.
When closed, the catalog advertises text only and new image tasks are rejected
before route selection, quota reservation, task creation or supplier upload.
Existing request receipts still replay and original task GETs remain available.
Text-to-3D and other media paths keep their existing authorization and quota rules.

The organization's group must be active and explicitly publish the exact public
model in enabled `models_list_config.models`. The group must be OpenAI or Composite.
A Composite group additionally needs an enabled exact route for endpoint `audio`
or `model3d`, target `openai`, and the exact native model listed below. `any`, chat,
unknown endpoints, prefix routes and automatic detectors cannot authorize this path.

Bind an API-key account in that group with all of:

| Public model | `extra.media_provider` | Exact `credentials.base_url` | Explicit model mapping value |
|---|---|---|---|
| `seed-tts-2.0` | `volcengine_speech` | `https://openspeech.bytedance.com` | `seed-tts-2.0` |
| `tripo-v3.1-standard` | `tripo` | `https://openapi.tripo3d.com/v3` | `v3.1-20260211` |

Initialize these provider fields through the existing authenticated admin account
API (`POST /api/v1/admin/accounts` or `PUT /api/v1/admin/accounts/:id`). Use
`platform: openai`, `type: apikey`, and the organization's group ID. The account
editor preserves this provider metadata and explicit mappings. Composite route
editing and preview both expose the audio and 3D endpoints.

Keep the supplier credential in the server's existing account secret storage as
`credentials.api_key`. Speech uses `X-Api-Key` and resource `seed-tts-2.0`; it never
reuses an Ark bearer. Tripo uses bearer authentication. A reseller host, wildcard
mapping, missing credential or unauthorized group stops before dispatch. There is
one selected account per submission and no fallback to ToAPIs, chat or Edge TTS.

The reviewed `internal/mediatasks/seed_tts_voices.json` snapshot contains 473
official TTS2 presets (266 native `_uranus_bigtts`, 207 public `ICL_` presets),
from the official tone list updated 2026-11-06. Public `ICL_` speakers do not
consume or grant access to private `S_` clone slots. The domestic
`openspeech.bytedance.com` resource and unidirectional endpoint cover the listed
regional/mode restrictions. This is documented resource compatibility, not 473
successful account synthesis receipts; supplier authorization/balance failures
still follow the existing task error path. Both the media and voice-asset
catalogs use this same fixed whitelist; arbitrary speakers remain rejected.

Optional `preview_url` values are public official samples only. All 473 snapshot
values were read from the official console's read-only `ListSpeakers` response,
using the exact observed URLs on `lf3-static.bytednsdoc.com`; exceptional names
and formats are preserved. Missing samples remain absent; catalog/asset creation
never submits a billable synthesis to produce a preview.

## API and durable behavior

- `GET /v1/media/models`: the two public models, actual route availability,
  `error_code` when unavailable, approved voice/scene/emotion choices and enabled
  3D modes (text only by default). Availability does not replace the quota check.
- `POST /v1/audio/generations`, `POST /v1/model3d/generations`: require a stable UUID
  in `X-Client-Request-ID`. Audio accepts model/input/voice/scene/emotion/instruction/
  speed/response_format; 3D accepts model/prompt or, when its independent gate is
  enabled, model/image with a bounded inline PNG/JPEG/WebP data URL.
- `GET /v1/audio/:id`, `GET /v1/model3d/:id`: owner-bound task status and usage.
- The same paths plus `/content`: authenticated private MP3 or self-contained GLB.

Idempotency belongs to `(organization, kind, client request ID)`. Rotating the
organization service key cannot create another generation or hide old output.
The original key ID is audit metadata. A changed normalized payload conflicts.
Task reads check organization and kind before any provider request. Polling stays
on the original group and supplier account after a key/group change.

Migration 247 extends the quantity constraints and adds durable task metadata,
provider receipts and private bytes in PostgreSQL. Input text, credentials and
signed supplier URLs are not stored. Audio is limited to 16 MiB; GLB to 128 MiB.
The GLB validator checks binary version/length/chunks, embedded buffers/images,
and rejects external URI/URL fields, including in extensions. Downloads allow only
the exact `cdn.tripo3d.ai` and `openapi.cdn.tripo3d.com` hosts, pin DNS-verified public IPs for TLS, reject
redirects, and send no supplier authorization to storage. Any newly observed CDN
host requires official evidence and a reviewed allowlist update.

The second host was verified on 2026-11-07 from the authenticated official task
query for an existing successful standard generation. Its signed `output.model_url`
used `openapi.cdn.tripo3d.com`; rejecting that host left the completed provider
task in `model3d_content_unavailable`. This addition does not permit wildcard
subdomains or redirects. Recover affected tasks by querying their existing task
ID; never submit another generation to retrieve an already completed result.

A persistent quota reservation precedes task dispatch. Concurrent duplicates share
one task. A failure before task insertion can be retried with the same ID and
reuse its reservation; random-ID generation happens before reservation. A task
with uncertain submission never automatically submits again. Execution lost at
restart becomes `indeterminate` after its lease; a known Tripo ID can be polled
using the original account. Unknown results retain reservations. Confirmed
non-billable rejection releases once; a failed Tripo task with positive credits
consumes one standard task. A failed task without a cost receipt remains uncertain.

Terminal state and output commit before quantity settlement. Authenticated GET
reconciles a missed settlement without generating again. Concurrent polls settle
the committed terminal record. HTTP 408/499, transport failures, incomplete audio,
missing terminal SSE success and unsafe/unavailable output retain the reservation.
There is no timeout refund. A supplier error that arrives before any audio is a
definite failure (below); everything else that is unresolved needs the reconciliation
in the next section, or an operator, for an unrecoverable speech submission or a task lost before a provider ID was saved.

Speech scene/emotion presets combine into one documented TTS2 `context_texts`
instruction. They do not claim TTS1 numerical emotion control or guarantee voice
quality. Image-to-3D defaults to unavailable; costly/premium profiles are rejected.

## Speech failures and unresolved audio (migration 258)

**Definite failure.** When the supplier answers a speech request with an error
event before any audio and before the terminal event, the task is `failed`,
settles zero and releases its reservation. Error code `speech_provider_rejected`
(or the existing `media_provider_unauthorized` / `media_provider_rejected` for the
two known supplier codes); the response tells the caller to retry with a new
request ID, because the same ID replays this task. Only an explicit supplier answer
counts: a transport error, a non-200 other than the known 4xx refusals, a stream
that is cut or malformed, and any error after audio or after the terminal event
stay `indeterminate` and keep the reservation.

**Supplier error kept for diagnosis.** `provider_error_code` (the supplier's own
code, or `http_<status>` for a refused HTTP request) and `provider_error_message`
(at most 160 characters, with URLs and long identifier-like tokens replaced by
`[redacted]`; never the input text or a key) are stored on the task row and logged
once as `media_task provider_error ...`. They are not part of any task response.

**Reconciliation of unresolved audio.** A sweep runs hourly (first run a minute
after start, only while `WXM_OFFICIAL_MEDIA_ENABLED=true`). It selects tasks with
`kind='audio'`, `status='indeterminate'`, no output bytes and no change for more
than 24 hours, and logs `media_reconcile ...` with counts, units, the oldest
timestamp, counts by error code and up to 20 task IDs. By default it only reports.
With `WXM_MEDIA_RECONCILE_EXECUTE=true` it also marks each task `failed` with error
code `media_reconciled_no_output`, settles zero and releases the reservation, one
transaction per task and at most 200 tasks per sweep, and writes one row to
`organization_media_task_reconciliations` (previous status and error code, supplier
code, quantity, released units, since when). Tasks with output, younger tasks and
all 3D tasks are never touched. Nothing is resubmitted and no price changes. The
backlog that exists before this change should be rehearsed on a copy first; turning
the switch on settles it at the next sweep.

## Organization clone-slot administration

Administrators can read or explicitly manage an existing organization through
`GET` and `PUT` on
`/api/v1/admin/organization-services/:issuer/:environment/:organization_id/voice-clone-slots`.
The route validates the existing issuer/environment/organization identity and
never creates an organization. Responses use the regular `{code,message,data}`
envelope. The data contains `organization_id`, `organization_issuer`,
`organization_environment`, `user_id`, `managed`, `version`, `total_slots`,
`used_slots`, `available_slots`, `allocatable_slots`, `exhausted_slots`,
`retired_slots` and `total_remaining_trainings`. Counts never expose supplier
speaker IDs or account credentials. The last three fields were added by migration
256; a client that does not know them can ignore them.

An organization without a policy row reads `managed=false`, `version=0`,
`total_slots=0` and `available_slots=0`: cloning is disabled for it (see
"Cloning is off by default (migration 256)"). This read does not initialize a
policy, reserve inventory or contact a supplier.

PUT requires `Idempotency-Key` equal to the canonical lowercase UUID in
`request_id`, with this JSON body:

```json
{
  "request_id": "e134109b-546d-4a72-8eb6-ac4bb6c136a7",
  "expected_user_id": 42,
  "expected_version": 0,
  "total_slots": 2,
  "reason": "Contract adjustment"
}
```

`expected_user_id` must match the current organization service user.
`expected_version` is a nonnegative integer below the signed 64-bit maximum;
`total_slots` is an integer in `0..1000000000`. The trimmed reason has 1..500
Unicode characters. Missing/null fields, noninteger numbers, unknown fields,
trailing JSON and bodies above 16 KiB are rejected. Each successful new request,
including an unchanged total, increments the version and records the authenticated
administrator, reason and before/after totals. A replay of the same normalized
parameters for `(user_id, request_id)` returns its original durable receipt before
checking the current version; different parameters conflict. The successful PUT
adds `request_id` to its response data.

Slots represent actual already configured prepaid `S_` speaker IDs from the
selected supplier account's `extra.voice_clone_speaker_ids` shared inventory or
`extra.voice_clone_speaker_ids_by_user["<service-user-id>"]` organization list.
`allocatable_slots` is the number of additional eligible unclaimed, unreserved
speakers, not a maximum total. A UI may propose at most `total_slots +
allocatable_slots`; the write transaction rechecks current inventory and ownership.
This API never purchases capacity, creates speaker IDs, trains a voice or performs
synthesis.

Migration 252 adopts every historical claim, including soft-deleted assets, into
its organization ownership. A slot is used while a clone asset holds its speaker,
including failed and indeterminate assets. Reductions cannot go below used capacity
and release only unused reservations. A managed organization can claim only its
own reserved speakers; a managed zero total cannot borrow shared inventory.
Legacy organizations also cannot claim another organization's reservation. Catalog
availability applies the same ownership filter. Existing asset reads and synthesis
retain their existing authorization path. Inventory rows are locked in the same
global `(account_id, speaker_id)` order for administration and clone claims.

### Releasing deleted clones (migration 253)

Deleting a clone keeps the asset row (request replay, audit) and, once its
training has settled (`ready` or `failed`), frees the speaker in the same
transaction. The speaker stays reserved for the same organization; since
migration 256 it never returns to a shared pool. A clone still training or
unconfirmed keeps its speaker. Migration 253 applied the same rule to historical
deletions (a legacy organization's speakers were returned to the shared pool
then; 256 no longer offers that pool to anyone).

A prepaid `S_` speaker can be trained 15 times and an activated speaker never
again; this service never activates speakers. A released speaker carries
`released_at`, meaning this platform trained it. The clone preflight still
refuses any trained speaker unless it carries that marker and the supplier
reports a finished, unactivated voice with `available_training_times > 0`. The
remaining count before overwriting is stored as the asset's `training_baseline`;
a later `ready` or `failed` is adopted only after the supplier count drops below
it, so a lost training request can never surface the previous owner's voice.
An activated or exhausted speaker, or one trained outside this platform, is
marked `retired_at`: it is never offered, allocated or counted as allocatable,
and operators replace it with new prepaid inventory.

Rollback below 253 needs a data step first. An older binary counts every clone
row as used and would offer unclaimed speakers, including retired ones. Disable
new clone creation before switching back, then re-attach every unclaimed speaker
with a deleted clone to its newest deleted asset (not only `released_at` rows):

```sql
UPDATE organization_voice_speaker_slots s SET asset_id = d.id
FROM (SELECT DISTINCT ON (account_id, speaker_id) id, account_id, speaker_id
      FROM organization_voice_assets WHERE kind = 'clone' AND deleted_at IS NOT NULL
      ORDER BY account_id, speaker_id, deleted_at DESC, id DESC) d
WHERE s.asset_id IS NULL
  AND s.account_id = d.account_id AND s.speaker_id = d.speaker_id;
```

This cannot restore old accounting once a released speaker has moved on. Older
slot administration then returns 503 (`used > total`, or the claimed-speaker count
differs from the clone-row count) in two cases:

- the speaker was claimed again, so two clone rows refer to one speaker;
- another organization now reserves the speaker. The data step attaches the
  earlier organization's deleted asset to that reservation, so neither
  organization's counts match and the reserving organization cannot clone on it.

Do not delete asset history to force those counts to match. Prefer a forward fix;
existing asset synthesis retains its own authorization path. After the data step,
list affected organizations with this read-only query before any application
rollback. It counts as the older binary does: every clone row is used, and a
claimed speaker belongs to its reservation first, then to the asset holding it:

```sql
WITH legacy AS (
    SELECT user_id, COUNT(*) AS used FROM organization_voice_assets
    WHERE kind='clone' GROUP BY user_id
), held AS (
    SELECT COALESCE(s.allocated_user_id, a.user_id) AS user_id, COUNT(*) AS used
    FROM organization_voice_speaker_slots s
    JOIN organization_voice_assets a ON a.id=s.asset_id GROUP BY 1
)
SELECT user_id, COALESCE(l.used,0) AS legacy_used,
       COALESCE(h.used,0) AS held_speakers, p.total_slots
FROM legacy l FULL JOIN held h USING (user_id)
LEFT JOIN organization_voice_slot_policies p USING (user_id)
WHERE COALESCE(l.used,0) <> COALESCE(h.used,0)
   OR (p.managed AND COALESCE(l.used,0) > p.total_slots);
```

Keep the added columns and all history on application rollback. The data step
does not recreate an old voice already overwritten at the supplier.

Errors use the HTTP status as envelope `code` and a fixed `message`:

| HTTP | Message |
|---|---|
| 400 | `voice_clone_slot_request_invalid` |
| 404 | `organization_not_found` |
| 409 | `organization_identity_mismatch` |
| 409 | `voice_clone_slot_version_conflict` |
| 409 | `voice_clone_slot_below_used` |
| 409 | `voice_clone_slot_inventory_insufficient` |
| 409 | `voice_clone_slot_idempotency_conflict` |
| 503 | `voice_clone_slots_unavailable` |

Keep migration 252, slot ownership, policy and audit/receipt rows on application
rollback. Rolling back to an application that predates reservation-aware clone
claims requires disabling new clone creation; otherwise that version could claim
speakers reserved for another organization. Existing assets must not be deleted
to reclaim prepaid slots.

### Slot inventory: per-slot detail, batch import, assignment (migration 257)

Prepaid speakers no longer have to be pasted into an account's
`extra.voice_clone_speaker_ids`. Migration 257 adds `imported_at` to
`organization_voice_speaker_slots`, a `kind` (`set`/`assign`) to
`organization_voice_slot_changes`, and the `organization_voice_slot_imports`
audit table. A speaker imported for an account is offered to the groups that route
to that account, exactly like a listed one, and still needs a verified supplier
count (`remaining_trainings > 0`) and an organization reservation before it can
train. Trainings are the supplier's own 15 per speaker, passed through 1:1.

All routes are under `/api/v1/admin`. No response carries a full `speaker_id`, a
key or account credentials: a slot has `slot_ref` (12 hex of a hash) and
`slot_label` (`S_****` + last four characters + `·` + the first four hex digits
of the speaker's SHA-256, e.g. `S_****zpf2·3f9a`; the digits grow to six or more
only for speakers whose labels would otherwise repeat in the same list or import).

| Route | Purpose |
|---|---|
| `GET /voice-clone-slots/inventory?assignment=assigned\|unassigned&state=&limit=&offset=` | Platform inventory: `counts` (total, assigned, unassigned, allocatable, in_use, exhausted, retired, unverified, total_remaining_trainings) and one page of slots |
| `GET /organization-services/:issuer/:environment/:organization_id/voice-clone-slots/items` | The slots reserved for one organization |
| `POST /voice-clone-slots/import` | `{request_id, account_id, speaker_ids[<=200], reason}`; `Idempotency-Key` must equal `request_id` |
| `POST /organization-services/.../voice-clone-slots/assign` | `{request_id, expected_user_id, expected_version, count, reason}`: adds `count` to the organization's total |

A slot's `state` is `in_use` (held by a voice, even when it has no trainings
left), else `retired`, else `unverified` (never confirmed with the supplier), else
`exhausted` (`remaining_trainings = 0`), else `free`. `organization` is null for
inventory that belongs to nobody.

Import validates every entry (`S_` + up to 120 letters, digits, `_`, `-`), drops
repeats within the request, leaves speakers already on record (under any account)
untouched, and reports each entry by its position as `imported`, `invalid`,
`duplicate` or `already_present`; entries are never echoed. It then runs the same
read-only `get_voice` check as `cmd/voice-slot-reconcile` for the newly added
speakers only, eight at a time, and records the result in the response and the
audit receipt (`reconcile`: verified, unconfirmed, activated, exhausted). A speaker
the supplier did not answer for stays unverified and is not offered; submit the
same list again (imported speakers still unverified are checked once more) or run
`voice-slot-reconcile --execute`. The import is idempotent by
`request_id`; the generic admin audit log omits the request body, and the
`organization_voice_slot_imports` row keeps only masked labels. The account must be
an active `volcengine_speech` API-key account at `https://openspeech.bytedance.com`
(`409 voice_clone_slot_account_invalid` otherwise).

Assignment reserves the speakers through the same transaction as setting a total
(`PUT /voice-clone-slots`), so versions, locking, the `409` errors above and the
receipt behave the same, and a retry with the same `request_id` returns the
original receipt even after the version has moved on. The change is recorded in
`organization_voice_slot_changes` with `kind = 'assign'`, the acting admin and the
reason. The pool must hold enough verified, unreserved speakers routed to the
organization, or it answers `409 voice_clone_slot_inventory_insufficient`.

Keep migration 257's column and tables on application rollback. An application
that predates it ignores imported speakers: they are never offered, so nothing is
claimed through them.

### Automatic clone reclamation (migration 254)

Migration 254 adds `last_used_at`, `organization_voice_member_states`,
`organization_voice_usage_tracking` and the append-only
`organization_voice_reclaims` audit. It does not delete voices or release
inventory. Existing assets are dated from the migration, new ones from creation.
Keep these columns and tables on application rollback.

All four flags below default to false; an EXECUTE flag alone has no effect:

| Capability | Preview / tracking | Deletion |
|---|---|---|
| Inactive members | `WXM_VOICE_MEMBER_RECLAIM_ENABLED=true` | Also `WXM_VOICE_MEMBER_RECLAIM_EXECUTE=true` |
| Idle clones | `WXM_VOICE_EXPIRY_RECLAIM_ENABLED=true` | Also `WXM_VOICE_EXPIRY_RECLAIM_EXECUTE=true` |

`WXM_VOICE_EXPIRY_IDLE_DAYS` defaults to **180** and accepts integers from 1 to
36500. Invalid values disable idle reclamation and log a configuration error.
Member reclamation has no grace period. Choose the idle period and confirm the
member disablement policy before enabling deletion.

WindHub does not own the tenant member ledger. A trusted tenant backend must
publish committed member changes with its organization service key using:

```http
PUT /v1/voice-assets/member-state
Content-Type: application/json

{"actor_id":"11111111-1111-4111-8111-111111111111","state":"disabled","version":1}
```

This request and `GET /v1/voice-assets/reclaim-preview` consume nothing, so a
depleted organization balance or an exhausted key quota does not block them.
Authentication is unchanged: expired or disabled keys, disabled organization
accounts and non-organization accounts are still refused.

States are `active`, `disabled` and `deleted`. `actor_id` is the same stable
member UUID used in `X-WindHub-Actor`; `version` is a positive, monotonically
increasing integer per member. Retry the same state/version safely; old versions
and conflicting same-version states return 409. Do not forward organization
keys to desktop clients. The authenticated key determines the organization;
the body cannot select another organization. Use a transactional outbox/retry
path and backfill existing inactive members before enabling execution. WindHub's
organization-service `users.status` is not a tenant member status.

Disabled or deleted members' settled clones become candidates. Executing member
reclamation also blocks new clone claims for a known inactive member. An `active`
event permits new recordings again; **it never restores reclaimed voices**,
whose speakers may already have been overwritten. Official presets and unsettled
training remain untouched. A refused claim returns the existing 503
`media_route_unavailable` response, whose message names the model channel rather
than the member state. Clients must handle an asset's 404 by clearing it and
requesting a new recording. The tenant should disclose this impact before
disablement.

Nothing settles training in the background. An unfinished clone keeps its speaker
until `POST /v1/voice-assets/{id}/refresh` is called for that member, so after
disabling a member the tenant backend should list their assets and refresh each
unfinished one. A clone marked `voice_clone_verification_pending` is never queried
again, and an unfinished clone that was already deleted cannot be refreshed; both
keep their speakers.

When idle tracking is enabled, an authorized clone synthesis resolution records
`last_used_at` atomically with a live-asset check. This conservatively counts an
allowed attempt even if quota reservation or generation later fails. Listing,
renaming, training refresh, existing task/content replay and client heartbeats do
not count, except that a clone becoming `ready` starts its idle period then, so a
late training result is never idle on arrival. Tracking is off when the
capability is off. Route all clone synthesis
through `voice_asset_id` before enabling idle deletion; direct speaker usage is
not observed by this tracker.

Idle time counts only while use is being recorded. The hourly scan keeps the
start of tracking and a heartbeat in `organization_voice_usage_tracking`. A clone
is an idle candidate only when both its last use and that start are older than the
idle period, so after first enabling the flag there are **no idle candidates, in
preview or execution, for one full idle period** (180 days by default). If the
heartbeat is missing for more than 24 hours (flag switched off, long outage) the
window starts again. Shorter gaps are tolerated and uses during them are not
recorded. Run every instance with the same flags: an instance with tracking off
does not record the uses it serves. The scan logs
`voice_reclaim idle_tracking since=... earliest_idle_candidates=...`.

With either capability enabled, the application scans on startup and hourly.
Each organization processes at most 100 candidates per scan; responses and logs
mark `limit_reached` so a capped preview is not mistaken for a complete inventory.
Executable candidates lead the batch so one preview-only category cannot starve
the other executor. Preview returns one batch; keep execution off and add cursor
paging before an organization needs complete per-asset review above this limit.
With execution flags false it only reports candidates. The authenticated
`GET /v1/voice-assets/reclaim-preview` always previews the caller's organization,
even when execution is enabled; it never deletes assets. Responses include actor,
asset, reason and last-use time; internal speaker/account IDs stay private.
Inactive-member reasons take precedence over idle expiry, so expiry execution
cannot bypass a member preview gate. Training/indeterminate assets are skipped.

Deletion and audit insertion share the original organization lock and one
transaction. Speakers are locked in the same global order as slot administration.
The audit records user/organization, actor, asset, supplier account/speaker,
`member_disabled` / `member_deleted` / `idle_expired`, and reclamation time; the
asset ID is unique. Reservations remain with their organization, and a speaker
with no trainings left retires, exactly as when a member deletes the voice. Audit
failure rolls back both deletion and release. No supplier request runs during
reclamation.

Rollout:

1. Retain the current application/image and database backup; apply migrations
   through 254 with all four flags false. Verify migration receipts and keep 253
   unchanged (checksums are enforced).
2. Wire tenant events and validate membership backfill and clone synthesis paths
   in the isolated test environment. Enable only the required ENABLED flags,
   keeping both EXECUTE flags false. Inspect the preview endpoint and
   `voice_reclaim` logs; check limits, actors, idle cutoff and unsettled holds.
   Member candidates appear at once; idle candidates appear only after one full
   idle period of tracking, so review them then.
3. With the idle period and member policy confirmed, enable each EXECUTE flag
   independently and restart. Read back audit rows, soft-deleted assets and
   speaker ownership.
4. To stop or roll back, set both EXECUTE flags false and restart first, then
   disable both ENABLED flags and tenant event delivery, and restore the retained
   application if needed. Preserve migration 254, member versions, asset history
   and audits. Deletion/overwritten supplier voices cannot be undone by turning
   a flag off; do not run automatic data restoration. Versions below 253 also
   require the separate rollback data step and accounting check above.

Removing migration 254 is not part of an application rollback; older binaries
ignore its objects. If the schema itself must be removed, first run a binary
without reclamation and export the three tables. This **discards the reclaim
audit, member versions and usage history** and restores no voice:

```sql
BEGIN;
DROP TABLE organization_voice_reclaims;
DROP TABLE organization_voice_member_states;
DROP TABLE organization_voice_usage_tracking;
DROP INDEX organization_voice_assets_reclaim;
ALTER TABLE organization_voice_assets DROP COLUMN last_used_at;
DELETE FROM schema_migrations WHERE filename = '254_organization_voice_reclaim.sql';
COMMIT;
```

### Cloning is off by default (migration 256)

Cloning needs an explicit allowance. An organization can clone only when it has a
row in `organization_voice_slot_policies` with `total_slots > 0`, and only on
speakers reserved for it (`allocated_user_id`). The old fallback that let an
organization without a policy claim any unreserved speaker from
`extra.voice_clone_speaker_ids` is gone, so buying more prepaid speakers cannot
enable cloning for organizations nobody enabled.

A speaker is offered only when it is reserved for the organization, held by no
asset, not retired, and has `remaining_trainings > 0`. A speaker whose count was
never confirmed with the supplier has a NULL count and is not offered, not
claimable and not allocatable. `total_slots` is also a hard cap on held speakers.

Two refusals are reported separately, on `GET /v1/voice-assets/catalog`,
`GET /v1/voice-assets` (`cloning.reason`) and on `POST /v1/voice-assets/clone`
(HTTP 409, `error.code`):

| Code | Meaning | Fix |
|---|---|---|
| `voice_clone_disabled` | No policy, or `total_slots = 0` | Enable cloning for the organization |
| `voice_clone_slot_unavailable` | Enabled, but every speaker is held, exhausted or retired | Add speakers |

Deleting a voice (by the member or by reclamation) keeps the speaker reserved for
the organization and never restores supplier trainings. If the speaker has no
trainings left (`remaining_trainings = 0`) it is retired now; a speaker found
activated by the supplier is retired as soon as that is observed. `retired_reason`
records why: `trainings_exhausted`, `supplier_activated`, `external_trained`,
`manual_retired` or `legacy_unknown`. The last successful voice on an exhausted
speaker keeps synthesizing; only training again is refused. A retired speaker stays
with its organization for the record, and a replacement has to come from verified
unreserved inventory.

The slot summary counts different facts, and they can overlap (a retired speaker
that still serves a voice is in both `used_slots` and `retired_slots`):

- `total_slots`: the allowance. `used_slots`: speakers held by an asset.
- `available_slots`: speakers that can start a clone now. This used to be
  `total_slots - used_slots`, which overstated it whenever a speaker was retired.
- `exhausted_slots`: no trainings left but not retired yet (its voice still works).
- `retired_slots`: speakers that can never be trained again.
- `total_remaining_trainings`: supplier trainings left across non-retired speakers.
- `allocatable_slots`: verified, unreserved speakers an administrator can assign.

#### Starting values written by migration 256

Per organization, written once and safe to replay (existing policies are never
changed):

| Organization | Result |
|---|---|
| Already has a policy | Unchanged |
| No policy, holds speakers | `managed`, `total_slots` = number held, version 1; held speakers are reserved for it |
| No policy, holds nothing | `total_slots = 0`, version 1 (cloning disabled) |

Organizations created after the migration have no row and read as disabled. The
migration also adds `retired_reason` and `last_synced_at` to
`organization_voice_speaker_slots`, retires free speakers that have no trainings
left, and labels speakers retired earlier (`legacy_unknown`). It contacts no
supplier and trains nothing.

#### Confirming trainings left with the supplier

`remaining_trainings` is only filled by training or by this read-only command, which
queries `get_voice` for every speaker named in an eligible account's
`voice_clone_speaker_ids`, `voice_clone_speaker_ids_by_user`, or already on record.
It never trains and never spends a training. It prints counts only, never a
speaker ID or key. It is a dry run unless `--execute` is given:

```sh
go run ./cmd/voice-slot-reconcile            # report only
go run ./cmd/voice-slot-reconcile --execute  # record what the supplier confirmed
```

Only accounts routed to the speech supplier (`media_provider=volcengine_speech`,
the `openspeech.bytedance.com` base URL, an API key) are queried. A speaker the
supplier did not answer for is left unverified and the command exits non-zero. The
recorded count only goes down. An activated speaker is retired; so is a free one
with nothing left, while a held one keeps its voice until that voice is deleted.

**Release order.** Deploy the CRM change that accepts `total_slots >= used_slots +
available_slots` first: it is also valid against the current WindHub, and the CRM
before it answers 503 for any organization whose summary has an exhausted, retired
or unverified speaker. Then deploy the application and migration, run the command
with `--execute` against production at that release (production has 7 speakers;
until then 6 of them have no confirmed count and cannot start a clone), then buy and
add new speakers, run the command again, and only then raise an organization's
allowance in the CRM.

#### Rolling back past 256

The migration only adds columns and policy rows; keep them. An older binary reads
the new policy rows as managed organizations with a zero allowance, so even the old
code cannot borrow shared speakers for the organizations that existed at the
migration. Organizations created after the migration have no row, and an older
binary would again let them claim an unreserved speaker, so keep unreserved
speakers out of `voice_clone_speaker_ids` while running it.

## Isolated test runtime and rollback

No permanent isolated WindHub test runtime was identified in this repository.
`deploy/docker-compose.voice-3d-test.yml` provides an independent local/test-host
stack, without creating cloud resources. It has a distinct Compose project, fresh
PostgreSQL/Redis/data volumes, loopback port 48381, and mandatory new test-only
database/admin/JWT secrets. It never loads the production compose/env file. Pin
the gateway image to a validated, merged-main digest. Record which local and CI
checks actually ran; absent CI runs are not passing checks. The feature stays off.
The example admin email is an identifier, never a credential. Generate a fresh
admin password and other test secrets in a root-readable-only environment file;
do not put their values in logs, screenshots, release receipts or source control.
Generate each value independently with `secrets.token_hex(32)` and run Compose
directly. Do not use deployment wrappers that print credentials; always set the
admin password and JWT secret explicitly to avoid auto-generated secret logging.
Gateway/PostgreSQL/Redis are capped at 512/512/128 MiB, 0.5/0.5/0.25 CPU and
128/128/64 processes, with three 10 MiB log files per service. These are baseline
disabled-feature test limits, not a capacity claim for concurrent 128 MiB assets.

First verify image/source identity, the fresh database, migration 247, absence of
production account data, and authenticated disabled-route behavior. Wire tenant/CRM
test backends to this gateway over the host's authenticated test path. Configure
only synthetic organizations/grants and test credentials. No real paid generation,
new supplier key creation or production mutation is part of this slice's tests.

Before an approved test promotion retain the previous test gateway image digest
and volume identity. Disable the media flag and roll back only the test gateway
image if needed. Keep migration 247 and all task/quota records; do not drop the
database or volumes on application rollback. Pending tasks remain held for explicit
reconciliation. Test-stack disposal is a separate action after evidence retention.

## Verification

Focused protocol tests use in-process HTTP fixtures, not supplier calls. Repository
tests require explicit `MEDIA_QUOTA_TEST_DSN` for a disposable `media_quota_test`
database at 127.0.0.1 and create/drop only their generated schemas. CI provisions a
fresh PostgreSQL service so these tests execute instead of silently skipping.

The tests cover official payload/authentication, TTS2 instructions, partial audio,
HTTP timeout uncertainty, self-contained GLB/URL/IP restrictions, group model and
endpoint authorization, missing credentials, concurrent replays/last allowance,
key rotation, restart/content persistence, wrong organization/kind, failed task
insertion retry and legacy grant digest compatibility. Fixture success does not
prove supplier entitlement, paid generation, voice quality or deployed acceptance.

Official contracts:
- https://docs.volcengine.com/docs/doubao-voice/http-chunked-sse-unidirectional-streaming-v3?lang=zh
- https://docs.volcengine.com/docs/doubao-voice/tone-list-3?lang=zh
- https://developers.tripo3d.com/zh/docs/quick-start
- https://openapi.tripo3d.com/v3
