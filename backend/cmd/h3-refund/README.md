# h3-refund：按清单整笔退回未建单的 H3 预留

用途：把「没有任务号、回执未结算」的 H3 预留一次性退回。例如上游返回 HTTP 200 + RetCode 的拒单在修复前没有被识别为「明确未建单」，
预留一直冻结，修复上线后新代码不会自动处理这些旧回执。

它做的事和网关在「上游明确没有建单」时做的是同一件：以 `submission_rejected` 结算，同一个数据库事务里退回
个人余额、密钥额度与限速窗口、账号额度、组织额度预留（视频秒数）、`usage_logs.refunded_credits`，并标记回执已结算；
提交之后清同样的缓存。它**不直接写余额**，结算事务就是网关里的那一个（`usageBillingRepository.settleCompShareH3`）。

## 边界

- 只处理清单里列出的单号，不按条件扫描。笔数和合计都以传入的清单文件为准，工具里没有写死的数字；
  每次运行开头会打印清单的笔数和两侧合计，请和制作清单的人对一遍。
- 默认空跑，什么都不写。加 `--execute` 才退款。
- 每一笔在结算事务里、拿到用户行和回执行的锁**之后**，才核对清单上的条件：任务号为空、回执未结算、账号、积分、时长、
  组织额度预留标记（有预留时还核对预留秒数与状态为 `reserved`）。任何一项不符，这一笔整笔不动，报告「不符，跳过」，继续下一笔。
- 每笔一个事务，提交后才看下一笔；中途失败的那一笔整体回滚。重跑时已结算的单打印「已结算，跳过」，不会再退，所以任何中断都可以直接重跑。
- 不跑数据库迁移、不补系统密钥（不用 `InitEnt`）。库结构与代码不一致时，查询直接报错，而不是顺手改库。
- 输出只有单号、用户/密钥/账号编号和数字，没有密钥、提示词、请求体。

## 清单格式

CSV，表头必须包含 `request_id,user_id,api_key_id,account_id,seconds,credits,org_quota_reserved`，其余列（如 `created_beijing,resolution,images`）会被忽略。
单号不能重复，数值必须是正数，`org_quota_reserved` 只能是 `t` 或 `f`。格式不对整份清单直接拒绝，不猜。

## 参数

| 参数 | 含义 |
| --- | --- |
| `--file` | 清单文件（必填） |
| `--only <request_id>` | 只处理清单里的这一笔；不在清单里直接报错并且什么都不做 |
| `--execute` | 真的退款；不加就是空跑 |
| `--timeout` | 单笔允许的时间，默认 60s，超时该笔事务回滚 |

配置来自和网关相同的环境变量与配置文件（`DATABASE_*`、`REDIS_*`，以及 `DATA_DIR`/`/app/data/config.yaml`）。

输出：每笔一段，个人余额与组织额度预留分两行，退前退后的数字来自同一事务；末尾是两列表格，各有合计
（空跑为「合计（将退）」，执行为「合计（已退）」，只统计将退或已退的单）。
退出码 0 表示全部正常（包括全是「已结算，跳过」）；1 表示有不符、失败、未处理，或退款已提交但缓存清理出错，
或启动阶段就失败（清单无法解析、`--only` 不在清单里、连不上库、`--execute` 时 Redis 不可达，这几种都没有写入任何东西）；2 表示命令行用法错误。

| 结果 | 含义 |
| --- | --- |
| 将退款 | 空跑：核对通过，执行会退 |
| 已退款 | 执行：事务已提交 |
| 已结算，跳过 | 回执已经结算过，本次没有任何改动 |
| 不符，跳过 | 回执与清单不符（原因见同一行），这一笔没有动 |
| 失败 | 数据库或网络出错，该笔事务已回滚；后面的单标「未处理」并停止 |
| 未处理 | 前面有一笔失败，已停止；排除原因后重跑 |

## 缓存：独立进程清得掉吗

退款事务提交后，工具清下面这些缓存（和网关结算路径用的是同一个函数 `invalidateAfterCompShareH3Settle`，外加认证缓存）：

| 缓存 | 位置 | 工具怎么清 | 跨进程是否有效 | 清不掉时最迟多久自然更新 |
| --- | --- | --- | --- | --- |
| 用户余额 `billing:balance:<user>` | Redis | `DEL` | 是：网关读的就是这份 Redis | 5 分钟（TTL 只做减法抖动，不超过 5 分钟） |
| 密钥限速窗口用量 `apikey:rate:<key>` | Redis | `DEL` | 是 | 7 天（与最长窗口一致），所以 Redis 不可达时拒绝执行 |
| 调度快照里的账号额度 | Redis（`SetAccount`） | 从库重读账号后写回 | 是 | 下一次账号变更或调度重建 |
| API Key 认证快照（含用户余额、密钥已用额度） | 每个网关进程一份内存 L1（15 秒）+ Redis L2（300 秒） | 对该用户全部密钥：Redis `DEL` L2，再往频道 `auth:cache:invalidate` 发布，各网关进程订阅后清各自的 L1 | 是，前提是网关进程在订阅该频道（`PUBSUB NUMSUB` 可查） | L1 15 秒、L2 300 秒 |

依据（代码位置，已读）：`backend/internal/service/billing_cache_service.go`（`InvalidateUserBalance`、`InvalidateAPIKeyRateLimit` 只操作 `BillingCache`，即 Redis）、
`backend/internal/repository/billing_cache.go`（key 前缀与 TTL）、`backend/internal/service/api_key_auth_cache_impl.go`（`deleteAuthCache` 先清本进程 L1，再 Redis `DEL`，再发布失效广播；`StartAuthCacheInvalidationSubscriber` 订阅）、
`backend/internal/handler/grok_media.go`（网关在 H3 请求结束时对该密钥做同样的认证缓存清理）。

结论：不存在「只在进程内、独立进程清不到」的缓存。最坏情况是 Redis 不可达或广播丢失，此时用户最多看到旧数字：余额快照最多 5 分钟；
认证快照最多 300 秒（内存 L1 最多 15 秒）；限速用量偏高会让用户在这段时间内被更早限速，偏保守，不会多给额度。
工具在执行前 `PING` Redis，不通就拒绝执行；提交后缓存清理出错会在该笔下面打印警告并让退出码为 1，但退款本身已提交，不会重退。
缓存清理失败的补救（重跑不会重试缓存，因为那笔已经「已结算，跳过」）：

```sh
docker compose exec -T redis sh -c 'redis-cli DEL billing:balance:<user_id> apikey:rate:<api_key_id>'
```

## 在生产跑一次（不重启网关、不发版、凭据不出服务器）

**已在生产验证的路径（2026-12-10，25 笔冻结预留的那次）**：`docker cp` 把二进制和清单放进正在运行的网关容器，再用 `docker exec` 以网关进程同一个用户执行。
不用 `docker compose run`：生产的 `sub2api` 服务在 compose 里写死了固定 IP（172.22.0.4 / 172.31.0.3 / 172.21.0.2），被在跑的网关占着，
`compose run` 起一次性容器会报 `failed to set up container networking: Address already in use`（失败发生在启动前，不留容器）。
这条路径不重启任何容器，凭据只在容器里；代价是在网关容器里多占一个短进程、留下一个临时目录，用完必须删。

下面以容器名 `sub2api`、容器内用户 `1000:1000`（与网关进程一致，用 `docker exec sub2api id` 与 `docker top sub2api` 核对）为例；换环境先核对这两项。

1. 构建（任意有 Go 的机器；产物是静态二进制，不含凭据）：

   ```sh
   cd backend
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o h3-refund ./cmd/h3-refund
   sha256sum h3-refund
   ```

2. 把 `h3-refund` 与清单文件传到服务器，例如 `/opt/h3-refund/`，在服务器上再核对一次 `sha256sum`。清单里只有单号、编号和数字。

3. 放进网关容器并核对哈希（目录名带提交号，避免与别的临时文件混在一起）：

   ```sh
   D=/tmp/h3-refund-<提交号前 9 位>
   docker exec -u 1000:1000 sub2api mkdir -m 0700 "$D"
   docker cp /opt/h3-refund/h3-refund sub2api:$D/h3-refund
   docker cp /opt/h3-refund/list.csv  sub2api:$D/list.csv
   docker exec -u 1000:1000 sub2api sh -c "chmod 0500 $D/h3-refund && sha256sum $D/h3-refund"
   ```

   容器里的哈希要与服务器上、构建机上的三处一致。`docker cp` 进去的文件属主可能是 root，读不到就 `docker exec -u 0 sub2api chown -R 1000:1000 "$D"`。

4. 空跑（不写任何东西）。先核对开头的「清单」一行：笔数与两侧合计要和制作清单的人给的数字一致：

   ```sh
   docker exec -u 1000:1000 sub2api "$D/h3-refund" --file "$D/list.csv"
   ```

   期望：`redis ping=ok`；全部为「将退款」；退出码 0；两侧合计与清单一致。出现「不符，跳过」先查原因，不要硬退。

5. 先退自己的测试单，把它的单号直接写进 `--only`（不要从清单里用 awk 按位置抠：清单可以有多余的列，按「最后一列」或固定列号取会取错）：

   ```sh
   docker exec -u 1000:1000 sub2api "$D/h3-refund" --file "$D/list.csv" --only <测试单的 request_id> --execute
   ```

   核对：该笔「已退款」，余额「退前 -> 退后」差值等于该笔积分，退出码 0。再跑一次同样的命令，应打印「已结算，跳过」。

6. 退其余的（去掉 `--only`；刚退过的那笔会显示「已结算，跳过」）：

   ```sh
   docker exec -u 1000:1000 sub2api "$D/h3-refund" --file "$D/list.csv" --execute
   ```

7. 读回核对（只读）。再空跑一遍，期望全部「已结算，跳过」、退出码 0。数据库侧（容器名按生产实际，生产是 `sub2api-postgres`、`sub2api-redis`）：

   ```sh
   IDS=$(awk -F, 'NR==1{for(i=1;i<=NF;i++)c[$i]=i;next}{printf "%s'"'"'%s'"'"'", (n++?",":""), $c["request_id"]}' /opt/h3-refund/list.csv)
   docker exec -i sub2api-postgres sh -c 'psql -X -U "$POSTGRES_USER" -d "$POSTGRES_DB"' <<SQL
   -- 回执：笔数、已按 submission_rejected 结算的笔数、退回积分合计（应等于清单合计）
   SELECT count(*) AS orders,
          count(*) FILTER (WHERE settled_at IS NOT NULL AND settled_status='submission_rejected') AS refunded_orders,
          round(sum(refunded_credits),4) AS refunded_credits
     FROM media_task_charges WHERE request_id IN ($IDS);
   -- 组织额度预留：只应有 failed，秒数合计应等于清单里组织额度预留的秒数
   SELECT status, count(*) AS reservations, sum(units) AS seconds
     FROM organization_media_reservations WHERE request_id IN ($IDS) GROUP BY status;
   -- 用量记录
   SELECT count(*) AS usage_rows, round(sum(refunded_credits),4) AS refunded_credits
     FROM usage_logs WHERE request_id IN ($IDS);
   SQL
   ```

   缓存侧：

   ```sh
   # 订阅失效广播的网关进程数，应大于 0（等于在跑的网关实例数）
   docker exec sub2api-redis sh -c 'redis-cli PUBSUB NUMSUB auth:cache:invalidate'
   # 退款用户的余额与密钥限速缓存：刚清完应为 0（已被网关新流量重新写入时，值应与数据库一致）
   docker exec sub2api-redis sh -c 'redis-cli EXISTS billing:balance:<user_id> apikey:rate:<api_key_id>'
   ```

   （redis 需要密码时按生产的写法补 `-a`，不要把密码写进命令历史或日志。）

8. 清理：删掉容器里的临时目录，并确认没有残留进程：

   ```sh
   docker exec -u 1000:1000 sub2api rm -rf "$D"
   docker exec sub2api ls /tmp | grep h3-refund || echo clean
   ```

   服务器上的 `/opt/h3-refund/`（二进制、清单、输出）按保留要求另行处理，不在这里自动删。

`docker compose run` 只在服务没有固定 IP 的环境里可用（例如本地或测试环境）：
`docker compose run --rm --no-deps -T -v <h3-refund>:/h3-refund:ro -v <list.csv>:/list.csv:ro --entrypoint /h3-refund sub2api --file /list.csv`。
生产不要用。

## 回滚

没有「撤销」命令：退款提交即是终态，工具本身也不会再动已结算的回执。已结算的单重跑是空操作。
如果清单本身错了（把不该退的单退了），需要另行制定修正方案，不要手改库。

## 测试

- `internal/h3refund`：清单解析、空跑与执行的输出、两列合计、`--only`、重复运行、不符跳过、失败停止与续跑（替身）。
- `internal/service`：条件核对、缓存清理的调用与失败处理。
- `internal/repository`（真实 PostgreSQL，需要 `H3_TEST_POSTGRES_DSN` 指向一次性夹具，没配会 SKIP）：组织额度链与个人余额链、重复运行、并发只退一次、
  不符跳过、事务内核对（只读检查通过后被抢先绑定任务号）、中途失败后续跑、`--only`。
