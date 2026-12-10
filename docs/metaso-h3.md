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

## Lines: MiniMax-H3-CompShare and MiniMax-H3-Metaso

Besides the legacy name `MiniMax-H3` (routing above, unchanged), clients can pick the vendor:

| Name | Display name | Served by |
| --- | --- | --- |
| `MiniMax-H3` | MiniMax H3 | priority order, failover only after a definite "no task" rejection (unchanged) |
| `MiniMax-H3-CompShare` | MiniMax H3（优云） | CompShare accounts only |
| `MiniMax-H3-Metaso` | MiniMax H3（秘塔） | Metaso accounts only |

* A line is served by an account only if the account's upstream is that vendor **and** the account's `credentials.model_mapping` contains the line name. Both are checked in code (`H3AccountServesLine`), so a line name written to the other vendor's account by mistake is ignored.
* **Pausing one vendor** is the existing switch: replace that account's `model_mapping` with the placeholder `{"MiniMax-H3-paused":"MiniMax-H3-paused"}`. The legacy name and that vendor's line stop selecting the account at once; the other vendor and the other line are untouched, and tasks already submitted (query, settlement, download) keep working because lookups never read the mapping. Resume by writing back both keys (`MiniMax-H3` and the line name; only the keys matter, the admin model whitelist writes each key to itself, which is what production uses).
* A line request never reaches the other vendor, including after a definite rejection: it fails over only to another account of the same vendor, otherwise the reservation is released in full and the user gets `h3_line_unavailable` ("这条线路暂时不可用，未扣积分…"). When the line has no serving account at all, nothing is reserved and the same error is returned with HTTP 503.
* The upstream request, price snapshot, settlement and refunds are identical to the legacy name: the body always carries the canonical model `MiniMax-H3`. The receipt stores the line name (`line` in the snapshot JSON, no migration); usage logs record the line name as `model` and `MiniMax-H3` as `upstream_model`; the organization video-seconds reservation records the line name as its `model`.
* Price: a line without its own `video_model_prices` row reads the `MiniMax-H3` row, so the two lines and the legacy name always cost the same. Giving a line its own row prices it separately without a code change.
* Specs per line: CompShare 480P/768P/1080P/2K/4K, 4–30 s. Metaso 480P/768P/1080P/2K (no 4K), 4–15 s, at most 5 images (at most one first and one last frame), no reference audio, no adaptive ratio without an image. Requests outside a line's range are rejected with HTTP 400 and an explanation **before** any reservation.
* Idempotency: the payload hash of a line request includes the line name, so the same `Idempotency-Key` on another line (or the legacy name) is a conflict (HTTP 400), not a silent replay. The legacy name's hash is byte-identical to before.
* Authorization: a group that lists `MiniMax-H3` in its custom model list and has a composite route for it lists and routes both lines too (`ExpandH3LineModels`, composite resolver reuse); a line appears in `/v1/models` only while some account's mapping serves it. No CRM change and no key rotation: the organization is authorized for `MiniMax-H3` only.
