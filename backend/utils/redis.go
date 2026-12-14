package utils

import (
	"context"
	"encoding/base64"
	"errors"
	"time"

	"github.com/007Secret/007Secret/config"
	"github.com/go-redis/redis/v8"
)

var RedisClient *redis.Client

const redisOpTimeout = 3 * time.Second

// ErrSecretAlreadyExists is returned when a generated storage key collides with
// an existing entry in Redis.
var ErrSecretAlreadyExists = errors.New("secret key collision")

func InitRedis() error {
	RedisClient = redis.NewClient(&redis.Options{
		Addr:         config.AppConfig.RedisAddr,
		Password:     config.AppConfig.RedisPassword,
		DB:           config.AppConfig.RedisDB,
		DialTimeout:  redisOpTimeout,
		ReadTimeout:  redisOpTimeout,
		WriteTimeout: redisOpTimeout,
	})

	opCtx, cancel := context.WithTimeout(context.Background(), redisOpTimeout)
	defer cancel()
	_, err := RedisClient.Ping(opCtx).Result()
	return err
}

func StoreSecret(ctx context.Context, key string, value []byte) error {
	opCtx, cancel := context.WithTimeout(ctx, redisOpTimeout)
	defer cancel()

	// 使用 base64 编码密文信封，并通过 SETNX 防止极低概率的键碰撞覆盖
	encodedValue := base64.StdEncoding.EncodeToString(value)
	created, err := RedisClient.SetNX(opCtx, key, encodedValue, config.AppConfig.ExpireTime).Result()
	if err != nil {
		return err
	}
	if !created {
		return ErrSecretAlreadyExists
	}
	return nil
}

// PeekSecret 读取密文但不删除，供上层先校验提取码（AES-GCM 认证解密）后再原子销毁，
// 避免输错一次提取码就销毁秘密。
func PeekSecret(ctx context.Context, key string) ([]byte, error) {
	opCtx, cancel := context.WithTimeout(ctx, redisOpTimeout)
	defer cancel()

	value, err := RedisClient.Get(opCtx, key).Result()
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(value)
}

// DeleteSecret 原子删除指定 key；返回 true 表示由本次调用成功消费（确保严格一次性读取）。
func DeleteSecret(ctx context.Context, key string) (bool, error) {
	opCtx, cancel := context.WithTimeout(ctx, redisOpTimeout)
	defer cancel()

	deleted, err := RedisClient.Del(opCtx, key).Result()
	if err != nil {
		return false, err
	}
	return deleted > 0, nil
}
