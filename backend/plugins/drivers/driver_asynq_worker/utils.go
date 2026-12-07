// Copyright 2026 Arctel.net
// SPDX-License-Identifier: AGPL-3.0-only

package driver_asynq_worker

import (
	"sync"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
)

type redisClientConnOpt struct {
	options redis.Options
}

func (opt redisClientConnOpt) MakeRedisClient() interface{} {
	return redis.NewClient(&opt.options)
}

type redisClusterConnOpt struct {
	options redis.ClusterOptions
}

func (opt redisClusterConnOpt) MakeRedisClient() interface{} {
	return redis.NewClusterClient(&opt.options)
}

type redisFailoverConnOpt struct {
	options                   redis.FailoverOptions
	maintNotificationsEnabled bool
}

func (opt redisFailoverConnOpt) MakeRedisClient() interface{} {
	client := redis.NewFailoverClient(&opt.options)
	// go-redis v9.16 does not expose maintenance notification settings on
	// FailoverOptions, so apply the configured mode before the client is used.
	client.Options().MaintNotificationsConfig = maintNotificationsConfig(opt.maintNotificationsEnabled)
	return client
}

func maintNotificationsConfig(enabled bool) *maintnotifications.Config {
	mode := maintnotifications.ModeDisabled
	if enabled {
		mode = maintnotifications.ModeAuto
	}
	return &maintnotifications.Config{Mode: mode}
}

var clientMu sync.Mutex

// RedisOpt asynq Redis 连接配置（兼容 Standalone/Sentinel/Cluster）
var RedisOpt asynq.RedisConnOpt

// AsynqClient asynq 客户端，用于任务入队
var AsynqClient *asynq.Client

var asynqClientMu sync.RWMutex

// GetAsynqClient returns the active Asynq client, dynamically creating or refreshing it if needed.
func GetAsynqClient() *asynq.Client {
	asynqClientMu.RLock()
	if AsynqClient != nil {
		asynqClientMu.RUnlock()
		return AsynqClient
	}
	asynqClientMu.RUnlock()

	asynqClientMu.Lock()
	defer asynqClientMu.Unlock()
	if AsynqClient != nil {
		return AsynqClient
	}

	opt := RedisOpt
	if opt == nil {
		opt = NewRedisConnOpt()
		RedisOpt = opt
	}
	AsynqClient = asynq.NewClient(opt)
	return AsynqClient
}

// ResetAsynqClient resets the Asynq client so it will be re-created with current config.
func ResetAsynqClient() {
	asynqClientMu.Lock()
	defer asynqClientMu.Unlock()
	if AsynqClient != nil {
		_ = AsynqClient.Close()
		AsynqClient = nil
	}
}

var (
	keyPrefixMu sync.RWMutex
	keyPrefix   string
)

// SetKeyPrefix sets the redis key prefix for queue names.
func SetKeyPrefix(prefix string) {
	keyPrefixMu.Lock()
	defer keyPrefixMu.Unlock()
	keyPrefix = prefix
}

// GetKeyPrefix returns the redis key prefix for queue names.
func GetKeyPrefix() string {
	keyPrefixMu.RLock()
	defer keyPrefixMu.RUnlock()
	return keyPrefix
}

// NewRedisConnOpt 根据配置返回对应的 asynq Redis 连接选项
func NewRedisConnOpt() asynq.RedisConnOpt {
	return NewRedisConnOptWithConfig(redisWorkerConfig{})
}

// NewRedisConnOptWithConfig returns the asynq RedisConnOpt based on the provided configuration.
func NewRedisConnOptWithConfig(cfg redisWorkerConfig) asynq.RedisConnOpt {
	SetKeyPrefix(cfg.KeyPrefix)
	addrs := cfg.Addrs

	if cfg.ClusterMode {
		return redisClusterConnOpt{
			options: redis.ClusterOptions{
				Addrs:                    addrs,
				Username:                 cfg.Username,
				Password:                 cfg.Password,
				MaintNotificationsConfig: maintNotificationsConfig(cfg.MaintNotifications),
			},
		}
	}

	if cfg.MasterName != "" {
		return redisFailoverConnOpt{
			maintNotificationsEnabled: cfg.MaintNotifications,
			options: redis.FailoverOptions{
				MasterName:    cfg.MasterName,
				SentinelAddrs: addrs,
				Username:      cfg.Username,
				Password:      cfg.Password,
				DB:            cfg.DB,
			},
		}
	}

	addr := "localhost:6379"
	if len(addrs) > 0 {
		addr = addrs[0]
	}
	return redisClientConnOpt{
		options: redis.Options{
			Addr:                     addr,
			Username:                 cfg.Username,
			Password:                 cfg.Password,
			DB:                       cfg.DB,
			PoolSize:                 cfg.PoolSize,
			MaintNotificationsConfig: maintNotificationsConfig(cfg.MaintNotifications),
		},
	}
}

// PrefixedQueue 返回带前缀的队列名，用于 Cluster 模式隔离
func PrefixedQueue(queue string) string {
	prefix := GetKeyPrefix()
	if prefix == "" {
		return queue
	}
	return prefix + queue
}
