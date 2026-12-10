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

1. Create a Grok `apikey` account: `credentials.base_url=https://metaso.cn`, `credentials.api_key=<Metaso H3 key>`, `credentials.model_mapping={"MiniMax-H3":"MiniMax-H3"}`, same groups as the CompShare account, concurrency as agreed with the vendor.
2. Set `priority` lower than the CompShare account to prefer Metaso, higher to keep CompShare first. Both equal means normal weighted balancing.
3. Rollback: set the Metaso account `schedulable=false` (or delete it). Receipts already bound to it keep working while the account exists; no schema change is involved.
