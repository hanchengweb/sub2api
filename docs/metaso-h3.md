# Metaso MiniMax H3 video (second upstream)

`MiniMax-H3` can be served by two vendors that share one task record, billing, settlement and recovery path:

| | CompShare | Metaso |
| --- | --- | --- |
| Account `base_url` | `https://cp.compshare.cn` | `https://metaso.cn` |
| Create | `POST /minimax/v2/video_generation` | `POST /api/minimax/v2/video_generation` |
| Query | `GET /minimax/v2/query/video_generation/{id}` | `GET /api/minimax/v2/query/video_generation/{id}` |
| Resolution casing | `480P 768P 1080P 2K 4K` | `480p 768P 1080p 2K` (no 4K; casing matters) |
| Idempotency key | `Idempotency-Key` ≤128 | `Idempotency-Key` ≤256, same key + same body returns the same task |
| Task states | scheduled, moderating, queued, running, succeeded, failed, cancelled, blocked | processing (reported as `running`), queued, running, succeeded, failed, cancelled |
| Moderation | `blocked` task | HTTP 422 at submit (code 1026) or a failed task |
| Result link | CompShare CDN hosts | `https://files.metaso.cn/api/minimax/v2/video_generation/{id}/content?expires&signature` (signed, no auth header, observed validity about 7 days) |

The user-facing price is unchanged and identical for both vendors: the snapshot freezes the group's `video_model_prices['MiniMax-H3']` before any upstream is chosen.

## What goes to Metaso

Only requests Metaso's published price table covers: resolution 480p/768p/1080p/2K, duration at most 15 s (Metaso doubles the whole price above 15 s), at most 5 images with at most one first and one last frame, no reference audio or video, and a concrete ratio for text-only requests. Everything else (4K, over 15 s, ...) stays on CompShare. Every Metaso request sends `fast_mode=false`, `context_ir_enabled=false`, `generate_tail_frame=false` and an explicit `aigc_watermark`, so the vendor console switches cannot add a charge.

## Routing

Account `priority` decides the order (lowest number first, strict, adjustable in the admin UI without a release). Within the highest priority tier the usual scheduler picks; if that selection fails the lower tier is allowed.

The upstream rejection is classified before anything is retried:

* Definite "no task created": Metaso 400/401/402/403/429 or a connection that failed before it was established; CompShare 401/403/429. The reservation is released in full (status `submission_failover`, quota released too), the account is marked failed for this request, and the request is reserved again on the next H3 account under a new internal request id (`idempotencyKey#n`). With no other account the rejection is returned as before (`submission_rejected`).
* Final rejection without failover: HTTP 422 on either vendor (moderation or oversize), CompShare 400.
* Unknown outcome (timeout after sending, 5xx, 409, redirects): the reservation stays and nothing is sent to the other vendor. A repeat of the same `Idempotency-Key` re-sends the same body with the same key to the original Metaso account only; Metaso returns the original task, so there is no second charge. CompShare keeps its existing "query the original request" behavior.
* Once a task id is bound, query, recovery and download all go through that account; a replay of the same key returns the receipt without contacting any upstream.

Metaso 401/402/403/5xx go through the existing grok account-exception handling (`handleGrokAccountUpstreamError`): the account is temporarily unscheduled (402: 30 min, reason `grok payment required`) and an ops error is written. 429 only means the vendor's shared concurrency is full: it fails over without parking the account. A Metaso account parked for 402 is still used to read existing tasks: both the persisted pause and the in-memory runtime block exempt status queries, settlement and downloads of already-bound tasks (reason `grok payment required`; manually disabled accounts and credential failures keep the old rule). A Metaso error envelope returned with HTTP 2xx and no task id (`type=error` with `error.http_code`, or a `base_resp.status_code` of 1002/1004/1008/1026/2013) is converted to the equivalent HTTP status and handled exactly like that status; any other 2xx without a task id stays an unknown outcome. See `docs/compshare-h3.md` for the CompShare `RetCode` rules and evidence logging.

## Adding the account (release step)

1. Create a Grok `apikey` account: `credentials.base_url=https://metaso.cn`, `credentials.api_key=<Metaso H3 key>`, `credentials.model_mapping={"MiniMax-H3":"MiniMax-H3","MiniMax-H3-Metaso":"MiniMax-H3-Metaso"}` (the second key serves the Metaso line, see "Lines" below; this is what the admin model whitelist writes), same groups as the CompShare account, concurrency as agreed with the vendor.
2. Set `priority` lower than the CompShare account to prefer Metaso, higher to keep CompShare first. Both equal means normal weighted balancing.
3. Rollback: set the Metaso account `schedulable=false` (or delete it). Receipts already bound to it keep working while the account exists; no schema change is involved.

## Lines: chosen by operations, invisible to users

Users only ever see and pick `MiniMax-H3`. Which vendor serves it is an operations setting (CRM → gateway), stored in `settings.h3_line_policy`; the two line names `MiniMax-H3-CompShare` and `MiniMax-H3-Metaso` are internal. No user-facing surface may show a vendor or line name (`/v1/models` for ordinary keys, `/v1/capabilities/video`, error bodies, task results, usage, the console).

### Policy

* `settings.h3_line_policy` is JSON: `{"line":"compshare|metaso|auto","version":7,"updated_at":"…","updated_by":"<display name>","previous_line":"…","updated_by_id":"…","reason":"…"}`. A missing row, corrupt JSON or an unknown `line` means `auto` (version 0): the legacy behaviour (priority order, failover only after a definite "no task" rejection). Rolling back the whole feature is therefore "write `auto`" or "delete the row".
* The gateway owns the value. CRM calls `GET` / `PUT /api/v1/admin/h3-line` (admin key). `PUT` needs an idempotency key (`X-Idempotency-Key` or `Idempotency-Key`, 8–180 characters), `expected_version` and an `operator`; it writes with a compare-and-swap on the whole stored value, so of two concurrent edits only one succeeds (`409 h3_line_version_conflict`, body carries the current state). A line with no schedulable account cannot be selected (`409 h3_line_no_account`; `auto` is always allowed). Error bodies are `{"code":<status>,"message":"<error code>","reason":"<UPPER_CODE>","data":<state, conflict errors only>}`. A repeated key replays the original result, including an original conflict.
* Reads are cached in-process for 3 seconds (a write invalidates the writing instance at once; other instances lag at most one cache period). If the database read fails the previous value is kept; a cold start that cannot read falls back to `auto` and logs a warning.

### Resolving the line of a submission

Entry of `POST /v1/videos/generations` for the H3 model, in this order:

1. The same `Idempotency-Key` already has a receipt (including old-format payload hashes): its line is kept. Replays and continuations never depend on the current policy, so one key is one task and one charge across a switch.
2. Request header `X-H3-Line-Test: compshare|metaso`, honoured only when the key's owner is an administrator (ignored for everyone else, no error): that line, ignoring the policy. It is real, billed traffic.
3. The policy line; `auto` keeps the legacy path.

Whatever model name the request carries (`MiniMax-H3`, `MiniMax-H3-CompShare`, `MiniMax-H3-Metaso`) does not matter: the body model is rewritten to the resolved line before anything else reads it. The two line names stay accepted as input aliases indefinitely, because already installed desktop clients in personal-key mode keep submitting them.

### What a line means

* A line is served by an account only if the account's upstream is that vendor **and** the account's `credentials.model_mapping` contains the line name (`H3AccountServesLine`); a line name written on the other vendor's account is ignored.
* **Pausing one vendor** is still the existing switch: replace that account's `model_mapping` with the placeholder `{"MiniMax-H3-paused":"MiniMax-H3-paused"}`. Tasks already submitted (query, settlement, download, replay) keep working because lookups never read the mapping.
* A line submission never reaches the other vendor, including after a definite rejection: it fails over only to another account of the same vendor, otherwise the reservation is released in full and the user gets `h3_line_unavailable` ("视频生成暂时不可用，未扣积分，请稍后再试。"); with no serving account at all nothing is reserved and the same error is returned with HTTP 503.
* Upstream request, price snapshot, settlement and refunds are identical for every line: the body sent upstream always carries `MiniMax-H3`. The receipt stores the line (`line` in the snapshot JSON, no migration).
* Billing and usage: users see `MiniMax-H3` as the usage `model` (historical rows recorded under a line name are shown as `MiniMax-H3` in the user DTOs and the user model statistics); `upstream_model` stays `MiniMax-H3`; the line that served a request is only in the admin-only `model_mapping_chain` (`MiniMax-H3→MiniMax-H3-Metaso`), which is how administrators see usage per line. The organization video-seconds reservation records `MiniMax-H3`; reservations made under a line name before this change still settle (`h3QuotaModelMatches`).
* Price: a line without its own `video_model_prices` row reads the `MiniMax-H3` row, so every line costs the same.
* Specs (`internal/service/h3_line_spec.go`, the single source for validation, the capability endpoint and the admin API): CompShare 480P/768P/1080P/2K/4K, 4–30 s. Metaso 480P/768P/1080P/2K (no 4K), 4–15 s, at most 5 images (at most one first and one last frame), no reference audio, no adaptive ratio without an image. `auto` uses the union. A new submission outside the current range is rejected before any reservation with HTTP 400, `error.type=invalid_request_error`, `error.code=h3_spec_unsupported` and a neutral message that ends with "未扣积分". A replay is answered before the spec is checked.
* Idempotency: the receipt hash no longer contains the line, so the same `Idempotency-Key` under any of the three names is one task. Hashes written by the previous version (with the line inside the hash) are still recognised.
* `GET /v1/capabilities/video?model=MiniMax-H3` (any valid API key) returns the current allowed range (`resolutions`, `default_resolution`, `duration`, `max_reference_images`, `reference_audio`, `adaptive_ratio_without_image`, `policy_version`); `no-store`; other models get 404 `model_not_found`; no line or vendor names.
* `/v1/models`: only administrators' keys still list the line names (to pick them for a test); ordinary keys see `MiniMax-H3` only. The console playground proxies the capability endpoint at `/api/v1/playground/capabilities/video` and builds its options from it.
* Authorization: a group that lists `MiniMax-H3` in its custom model list and has a composite route for it also routes the two line names (`ExpandH3LineModels`, composite resolver reuse). No CRM change and no key rotation: the organization is authorized for `MiniMax-H3` only.

### Go-live and rollback

No migration, no new environment variable. Before operations picks a line the policy row does not exist, which is the previous behaviour. Roll the code back by deploying the previous image; a policy row that is left behind is ignored by the old code. A rollback while tasks submitted under a line name by the new code are still in flight leaves their organization-quota settlement validation failing until the new code is back, because the old code compares the stored reservation model with the line name; roll back before operations selects a line, or wait for the in-flight tasks to finish.
