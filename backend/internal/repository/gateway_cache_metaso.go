package repository

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

const metasoMediaPrefix = "h3_media:"
const metasoMediaDueKey = metasoMediaPrefix + "due"

var _ service.MetasoMediaStore = (*gatewayCache)(nil)

var pinMetasoImageAccount = redis.NewScript(`
	local bound = redis.call('GET', KEYS[1])
	if bound then return tonumber(bound) end
	if ARGV[1] == '0' then return 0 end
	redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
	return tonumber(ARGV[1])
`)

func (c *gatewayCache) PinMetasoImageAccount(ctx context.Context, groupID int64, sessionHash string, accountID int64, ttl time.Duration) (int64, error) {
	key := metasoMediaPrefix + "submit:" + strconv.FormatInt(groupID, 10) + ":" + sessionHash
	return pinMetasoImageAccount.Run(ctx, c.rdb, []string{key}, accountID, int64(ttl.Seconds())).Int64()
}

func metasoLeaseKeys(lease service.MetasoMediaLease) []string {
	return []string{metasoMediaPrefix + "active", metasoMediaPrefix + "uid:",
		metasoMediaPrefix + "uid:" + lease.UID}
}

var acquireMetasoMediaLease = redis.NewScript(`
	for _, key in ipairs(KEYS) do
		redis.call('ZREMRANGEBYSCORE', key, '-inf', ARGV[1])
	end
	local active = redis.call('ZCARD', KEYS[1])
	if KEYS[2] ~= KEYS[3] then
		active = redis.call('ZCARD', KEYS[2]) + redis.call('ZCARD', KEYS[3])
	end
	if active >= tonumber(ARGV[3]) then return 0 end
	redis.call('ZADD', KEYS[1], ARGV[2], ARGV[4])
	redis.call('ZADD', KEYS[3], ARGV[2], ARGV[4])
	redis.call('EXPIRE', KEYS[1], 691200)
	redis.call('EXPIRE', KEYS[3], 691200)
	return 1
`)

func (c *gatewayCache) AcquireMetasoMediaLease(ctx context.Context, lease service.MetasoMediaLease, limit int, now, expires time.Time) (bool, error) {
	// Unlabelled accounts share one conservative pool. An unlabelled task may
	// belong to any configured UID, so it also counts against each named pool.
	added, err := acquireMetasoMediaLease.Run(ctx, c.rdb, metasoLeaseKeys(lease),
		now.UnixMilli(), expires.UnixMilli(), limit, lease.ID).Int()
	return added == 1, err
}

func (c *gatewayCache) ReleaseMetasoMediaLease(ctx context.Context, lease service.MetasoMediaLease) error {
	keys := metasoLeaseKeys(lease)
	_, err := c.rdb.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.ZRem(ctx, keys[0], lease.ID)
		pipe.ZRem(ctx, keys[2], lease.ID)
		return nil
	})
	return err
}

var trackMetasoMediaTask = redis.NewScript(`
	local previous = redis.call('GET', KEYS[1])
	if ARGV[8] == '1' then
		local ttl = tonumber(ARGV[2])
		if previous then
			local remaining = redis.call('TTL', KEYS[1])
			if remaining >= 0 then ttl = math.max(1, remaining) end
		end
		if ARGV[7] ~= '' then
			redis.call('SET', KEYS[5], ARGV[4], 'EX', ttl)
		end
		redis.call('ZREM', KEYS[2], ARGV[4])
		redis.call('ZREM', KEYS[3], ARGV[6])
		redis.call('ZREM', KEYS[4], ARGV[6])
		redis.call('SET', KEYS[1], ARGV[1], 'EX', ttl)
		if previous then return 0 end
		return 1
	end
	if previous then
		if ARGV[7] ~= '' then
			local task = cjson.decode(previous)
			if task.SubmissionKey == ARGV[7] and task.Lease.ID == ARGV[6] then
				local ttl = redis.call('TTL', KEYS[1])
				if ttl > 0 then redis.call('SET', KEYS[5], ARGV[4], 'EX', ttl) end
				if not task.Settled or task.RefundPending then redis.call('ZADD', KEYS[2], 'NX', ARGV[3], ARGV[4]) end
			end
		end
		return 0
	end
	if ARGV[7] ~= '' then
		redis.call('SET', KEYS[5], ARGV[4], 'EX', ARGV[2])
	end
	redis.call('ZADD', KEYS[2], ARGV[3], ARGV[4])
	redis.call('ZADD', KEYS[3], 'XX', ARGV[5], ARGV[6])
	redis.call('ZADD', KEYS[4], 'XX', ARGV[5], ARGV[6])
	redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
	return 1
`)

func (c *gatewayCache) TrackMetasoMediaTask(ctx context.Context, task *service.MetasoMediaTask, due time.Time, ttl time.Duration) (bool, error) {
	data, err := json.Marshal(task)
	if err != nil {
		return false, err
	}
	keys := metasoLeaseKeys(task.Lease)
	terminal := "0"
	if task.ReadyToDequeue() {
		terminal = "1"
	}
	added, err := trackMetasoMediaTask.Run(ctx, c.rdb,
		[]string{metasoMediaPrefix + "task:" + task.Key, metasoMediaDueKey, keys[0], keys[2], metasoMediaPrefix + "image_request:" + task.SubmissionKey},
		data, int64(ttl.Seconds()), due.UnixMilli(), task.Key, task.CreatedAt.Add(ttl).UnixMilli(), task.Lease.ID, task.SubmissionKey, terminal).Int()
	return added == 1, err
}

func (c *gatewayCache) GetMetasoMediaTask(ctx context.Context, key string) (*service.MetasoMediaTask, error) {
	var task service.MetasoMediaTask
	data, err := c.rdb.Get(ctx, metasoMediaPrefix+"task:"+key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &task, json.Unmarshal(data, &task)
}

func (c *gatewayCache) GetMetasoImageSubmission(ctx context.Context, key string) (*service.MetasoMediaTask, error) {
	taskKey, err := c.rdb.Get(ctx, metasoMediaPrefix+"image_request:"+key).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	task, err := c.GetMetasoMediaTask(ctx, taskKey)
	if err == nil && task == nil {
		return nil, errors.New("H3 image request references a missing receipt")
	}
	return task, err
}

func (c *gatewayCache) DueMetasoMediaTasks(ctx context.Context, now time.Time, limit int64) ([]string, error) {
	return c.rdb.ZRangeByScore(ctx, metasoMediaDueKey, &redis.ZRangeBy{
		Min: "-inf", Max: strconv.FormatInt(now.UnixMilli(), 10), Count: limit,
	}).Result()
}

var pruneMissingMetasoMediaTask = redis.NewScript(`
	if redis.call('EXISTS', KEYS[1]) == 0 then
		redis.call('ZREM', KEYS[2], ARGV[1])
	end
	return 0
`)

func (c *gatewayCache) PruneMissingMetasoMediaTask(ctx context.Context, key string) error {
	return pruneMissingMetasoMediaTask.Run(ctx, c.rdb,
		[]string{metasoMediaPrefix + "task:" + key, metasoMediaDueKey}, key).Err()
}

var updateMetasoMediaTask = redis.NewScript(`
	local previous = redis.call('GET', KEYS[1])
	if not previous then
		redis.call('ZREM', KEYS[2], ARGV[3])
		return 0
	end
	redis.call('SET', KEYS[1], ARGV[1], 'KEEPTTL')
	if ARGV[2] == '' then
		redis.call('ZREM', KEYS[2], ARGV[3])
	else
		redis.call('ZADD', KEYS[2], ARGV[2], ARGV[3])
	end
	if ARGV[4] ~= '' and not cjson.decode(previous).Settled then
		local total = redis.call('INCR', KEYS[3])
		redis.call('EXPIRE', KEYS[3], 7776000)
		return total
	end
	return 0
`)

func (c *gatewayCache) UpdateMetasoMediaTask(ctx context.Context, task *service.MetasoMediaTask, due time.Time, _ time.Duration, orphanDay string) (int64, error) {
	data, err := json.Marshal(task)
	if err != nil {
		return 0, err
	}
	next := ""
	if !due.IsZero() {
		next = strconv.FormatInt(due.UnixMilli(), 10)
	}
	return updateMetasoMediaTask.Run(ctx, c.rdb,
		[]string{metasoMediaPrefix + "task:" + task.Key, metasoMediaDueKey, metasoMediaPrefix + "orphans:" + orphanDay},
		data, next, task.Key, orphanDay).Int64()
}

func (c *gatewayCache) LockMetasoMedia(ctx context.Context, key, token string, ttl time.Duration) (bool, error) {
	return c.rdb.SetNX(ctx, metasoMediaPrefix+"lock:"+key, token, ttl).Result()
}

var unlockMetasoMedia = redis.NewScript(`
	if redis.call('GET', KEYS[1]) == ARGV[1] then
		return redis.call('DEL', KEYS[1])
	end
	return 0
`)

func (c *gatewayCache) UnlockMetasoMedia(ctx context.Context, key, token string) error {
	return unlockMetasoMedia.Run(ctx, c.rdb, []string{metasoMediaPrefix + "lock:" + key}, token).Err()
}

func (c *gatewayCache) GetMetasoBalance(ctx context.Context, id int64) (*service.MetasoBalance, error) {
	data, err := c.rdb.Get(ctx, metasoMediaPrefix+"balance:"+strconv.FormatInt(id, 10)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var balance service.MetasoBalance
	return &balance, json.Unmarshal(data, &balance)
}

func (c *gatewayCache) CacheMetasoBalance(ctx context.Context, id int64, balance *service.MetasoBalance, ttl time.Duration) error {
	data, err := json.Marshal(balance)
	if err != nil {
		return err
	}
	return c.rdb.Set(ctx, metasoMediaPrefix+"balance:"+strconv.FormatInt(id, 10), data, ttl).Err()
}
