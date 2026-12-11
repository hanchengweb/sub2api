# CompShare MiniMax H3 video

The production `MiniMax-H3` video model uses the dedicated model API at `https://cp.compshare.cn`, not the CompShare cloud-resource API or the historical ToAPI protocol. Select it with a Grok API-key account whose base URL is exactly that HTTPS origin. Keep only its exact model mapping on the dedicated account and remove that one mapping from the historical ToAPI account.

Official contract: <https://www.compshare.cn/docs/minimax-h3/api/minimax-h3-video-api>.
Official supplier billing: <https://www.compshare.cn/docs/minimax-h3/billing>.

Generation uses `POST /v1/videos/generations`; task status and authenticated content use the existing video task endpoints. The adapter translates to the supplier's `/minimax/v2/video_generation` and `/minimax/v2/query/video_generation/{id}` API. Provider credentials and signed result URLs stay on the server.

Supported output tiers are 480p, 768p, 1080p, 2K and 4K; duration is any integer from 4 to 30 seconds, default 5. The adapter sends the supplier's exact uppercase resolution values. Aspect ratios are adaptive, 21:9, 16:9, 4:3, 1:1, 3:4 and 9:16. Image references and HTTPS audio references have no supplier surcharge. Paid prompt optimization, Skills, video references and callbacks are rejected until their complete contracts are implemented.

Configure all five `groups.video_model_prices['MiniMax-H3']` prices before enabling the new account. Prices are WindHub credits per output second. Convert the actual paid supplier-package cost into CNY before applying the existing margin and credit-conversion policy; supplier points are not WindHub credits.

H3 uses the existing balance and usage-billing system for provider-cost accounting. For organization service users with media quota configured, each new H3 request also reserves its bounded duration from the organization's video seconds. Cost reservation, seconds reservation and the H3 receipt commit atomically; insufficient or expired seconds reject the request before dispatch. Personal users and organizations without media quota retain balance-only accounting. Other models retain their existing organization quota rules.

The request reservation stores its owner, API key, account, payload identity and price snapshot with the unified debit. A caller-supplied `Idempotency-Key` identifies one request. A repeated key with different content is rejected; an uncertain submission is never automatically recreated. Preserve the returned original request/task identity for recovery.

Terminal settlement uses delivered resolution and output seconds. A high-resolution request delivered as 768p receives one difference refund; failed, cancelled or blocked tasks receive one full refund. Organization seconds settle to the delivered output seconds rounded up, or are released on verified failure, in the same transaction as the cost receipt. Unknown outcomes retain their reservations and must only be queried under the original identity. Tenant task polling uses these existing GET endpoints; a direct WindHub caller must continue querying its original task to observe terminal settlement.

The frozen `media_quota_request_id` marks new organization-quota receipts; responses report `billing_mode=organization_quota`. Historical receipts without that marker remain balance-only even if the organization now has seconds available. No historical backfill or extra deduction occurs. The authenticated content proxy accepts only the verified supplier result hostname and disables redirects.

Rolling back this change requires no schema rollback. Keep the previous image and the H3 routing/price snapshot. First let every new marked H3 request reach terminal settlement; an older application cannot settle their seconds. Do not roll back over unsettled marked requests or restore the database.

As with existing video refunds, an independently configured `user_platform_quotas` Grok spending limit conservatively retains gross reserved usage after a refund. Balance, API-key quota, account quota and usage-log amounts settle to the net delivered price. No media-quota grant is created or increased.

## Business errors inside an HTTP 2xx body

CompShare documents that a business error keeps the backend response and that "HTTP 200 with a non-zero `RetCode` also means the request failed" (general video API, error handling). Production shape (2026-12-10): `{"RetCode":226639,"Message":"空间已满，请删除部分素材或成片后重试","request_uuid":"..."}` with no task id. H3 has no published `RetCode` table.

**Submit.** A submission is "definitely not created" only when both hold: status 2xx, a numeric non-zero `RetCode` (integer, not a string or fraction), and no task reference anywhere in the body (`task`, `task_id`, `task_ids`, `id`, any non-empty value, at any depth). Then the reservation is released in full (`submission_failover` when another H3 account exists, otherwise `submission_rejected`, both release balance and organization video seconds), the order is re-reserved on the next account, and with nobody left the user gets HTTP 503 `h3_upstream_unavailable` with a fixed Chinese message that names no vendor and echoes no vendor text. Anything else keeps the old behavior: no refund, no failover, the original request id is queried later (2xx with neither code nor task id, broken JSON, a malformed task id, a non-zero code that still carries a task id).

**Query and download.** A non-zero `RetCode` on a status query (the H3 document's own `8039 job not found` form) never marks the task failed and never refunds; the task stays reserved and queryable. Only the task's own `status` settles it.

| RetCode | Class | Failover | Account parked | Basis |
| --- | --- | --- | --- | --- |
| 226639 | space full | yes | 10 min, `grok h3 storage full` | production observation |
| 226601, 226602, 226606 | account state (arrears, expired, not verified) | yes | 30 min, `grok h3 account restricted` | CompShare GPU error-code page, inferred for H3 |
| 226604 | capacity / rate limit | yes | no | same page, inferred |
| anything else | unclassified | no | no | conservative: refund, but a code we cannot classify may be moderation or parameters, and sending it to another vendor would repeat it; parking could stop the only H3 path |

Content moderation and parameter classes do not fail over. No CompShare `RetCode` is known for them yet; add a line to `compShareH3RetCodes` and the policy table in `service/h3_business_error.go` when one shows up in the ops error log.

**Parking** reuses the existing account-exception mechanism (`tempUnscheduleGrok`: persisted temp-unschedulable plus the in-memory runtime block). A parked H3 account takes no new orders but keeps serving status queries, settlement and downloads of existing tasks. Manually disabled, errored, non-H3 accounts and credential-failure pauses keep the old rule. Parking is not a credential failure; the pause lapses on its own.

**Evidence.** Every H3 submit or query failure and every unrecognised response writes a structured log line (`h3.upstream_evidence`) and an ops upstream-error event with the HTTP status, the vendor code, the vendor request id (`request_uuid` or response header) and a redacted body capped at 1 KB. Account keys, Authorization values, signed links, the user's prompt and reference image or audio addresses are removed even when the vendor echoes them.

**Both vendors unavailable.** A new H3 order with no schedulable account gets the unchanged error code `grok_media_no_eligible_account` with the message "视频生成暂时不可用，未扣积分，请稍后再试。" No reservation is made.

**Lines.** Operations choose which vendor serves `MiniMax-H3` (CRM → `settings.h3_line_policy`; users never see or pick a vendor, the internal line names `MiniMax-H3-CompShare` / `MiniMax-H3-Metaso` are only input aliases). A line uses the same canonical upstream request, price snapshot, settlement and refunds as `MiniMax-H3`. Policy, routing, pausing one vendor with the account `model_mapping`, per-line specs and idempotency rules are in `docs/metaso-h3.md` ("Lines").
