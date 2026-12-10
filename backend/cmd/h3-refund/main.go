// Command h3-refund 按一份显式清单，把没有任务号、未结算的 H3 预留整笔退回。
//
// 它不扫描、不按条件挑单：只处理清单里的单号，并且在结算事务的锁内再核对一遍清单上的
// 任务号、结算状态、账号、积分、时长与组织额度标记，不符就整笔不动。
// 退款走网关自己的结算事务（submission_rejected）：个人余额、密钥额度、账号额度、
// 组织额度预留、usage_logs 在同一个事务里退回，提交后清同样的缓存。
// 默认空跑，什么都不写；加 --execute 才退款。输出只有单号、编号、数字，没有密钥和提示词。
// 部署与运行步骤见同目录 README.md。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"time"

	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/h3refund"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func main() {
	listPath := flag.String("file", "", "refund list CSV (required): one explicit receipt per row")
	only := flag.String("only", "", "process only this request id from the list")
	execute := flag.Bool("execute", false, "actually refund (default is a dry run that writes nothing)")
	timeout := flag.Duration("timeout", 60*time.Second, "time allowed for each receipt")
	flag.Parse()
	if *listPath == "" {
		fmt.Fprintln(os.Stderr, "usage: h3-refund --file <list.csv> [--only <request_id>] [--execute]")
		os.Exit(2)
	}

	file, err := os.Open(*listPath)
	if err != nil {
		log.Fatalf("open list: %v", err)
	}
	entries, err := h3refund.ParseList(file)
	_ = file.Close()
	if err != nil {
		log.Fatalf("parse list: %v", err)
	}

	cfg, err := config.LoadForBootstrap()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	// 不跑迁移、不补密钥：库结构落后于代码时这里直接在查询上报错，而不是顺手改库。
	client, db, err := repository.OpenEntWithoutMigrations(cfg)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer func() { _ = client.Close() }()
	rdb := repository.InitRedis(cfg)
	defer func() { _ = rdb.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	// 缓存清理走 Redis（余额与限速缓存、调度快照、认证缓存的删除与广播）。Redis 不通时退款仍会提交，
	// 但缓存只能靠自然过期，所以执行前先探一下；空跑只报告，不拦。
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	pingErr := rdb.Ping(pingCtx).Err()
	cancel()
	if pingErr != nil {
		fmt.Printf("redis ping=失败: %v\n", pingErr)
		if *execute {
			log.Fatal("Redis 不可达，拒绝执行：退款提交后无法清缓存")
		}
	} else {
		fmt.Println("redis ping=ok")
	}

	billing, ok := repository.NewUsageBillingRepository(client, db).(service.CompShareH3RefundBilling)
	if !ok {
		log.Fatal("billing repository does not support H3 refunds")
	}
	schedulerCache := repository.NewSchedulerCache(rdb)
	accountRepo := repository.NewAccountRepository(client, db, schedulerCache)
	apiKeyRepo := repository.NewAPIKeyRepository(client, db)
	userRepo := repository.NewUserRepository(client, db)
	billingCache := service.NewBillingCacheService(repository.NewBillingCache(rdb), userRepo, nil, apiKeyRepo, nil, nil, cfg, nil)
	defer billingCache.Stop()
	scheduler := service.NewSchedulerSnapshotService(schedulerCache, nil, accountRepo, nil, cfg)
	apiKeys := service.NewAPIKeyService(apiKeyRepo, userRepo, nil, nil, nil, repository.NewAPIKeyCache(rdb), cfg)

	refunder := service.NewCompShareH3Refunder(billing, accountRepo, billingCache, scheduler, apiKeys)
	summary, err := h3refund.Run(ctx, entries, refunder, h3refund.Options{Execute: *execute, Only: *only, Timeout: *timeout}, os.Stdout)
	if err != nil {
		log.Fatalf("refund: %v", err)
	}
	if summary.NeedsAttention() {
		fmt.Fprintln(os.Stderr, "有单没有处理完或需要人看：见上面的结果；已结算的重跑不会再退")
		os.Exit(1)
	}
}
