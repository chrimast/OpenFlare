// Copyright 2026 Arctel.net
// SPDX-License-Identifier: AGPL-3.0-only

package upload

import (
	"Wavelet/core/contracts"
	"Wavelet/pkg/logger"
	"Wavelet/plugins/domain/upload/filesrv"
	"Wavelet/plugins/domain/upload/models"
	"Wavelet/plugins/domain/upload/shared"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// 上传域任务的通用元数据常量（TaskMetaDTO Category/Queue 复用）
const (
	taskCategoryUpload = "upload"
	taskQueueDefault   = "default"
)

const (
	// WarmImageCacheTask 图片压缩缓存预热任务标识
	WarmImageCacheTask = "upload:warm_image_cache"
	// TaskTypeWarmImageCache 图片压缩缓存预热管理类型
	TaskTypeWarmImageCache = "warm_image_cache"
)

var warmImageCacheMu sync.Mutex

// WarmImageCacheMeta represents the image cache warmup task metadata.
var WarmImageCacheMeta = contracts.TaskMetaDTO{
	Type:         TaskTypeWarmImageCache,
	AsynqTask:    WarmImageCacheTask,
	Name:         "预热图片压缩缓存",
	DisplayName:  "预热图片压缩缓存",
	Description:  "串行将文件管理中的图片转换为指定质量的 WebP 并写入永久缓存",
	Category:     taskCategoryUpload,
	SupportsTime: false,
	MaxRetry:     1,
	Queue:        taskQueueDefault,
	Retryable:    true,
	Params: []contracts.TaskParamDTO{
		{
			Name:        "quality",
			Label:       "Image quality",
			Type:        "string",
			Required:    true,
			Placeholder: "low / medium / high",
			Description: "WebP compression quality; must be low, medium or high",
		},
	},
}

// WarmImageCachePayload is the image cache warmup task payload.
type WarmImageCachePayload struct {
	Quality string `json:"quality"`
}

// WarmImageCacheHandler serially warms compressed image cache entries.
type WarmImageCacheHandler struct{}

var (
	_ task.TaskHandler      = (*WarmImageCacheHandler)(nil)
	_ task.PayloadValidator = (*WarmImageCacheHandler)(nil)
)

// ValidatePayload validates and normalizes image cache warmup parameters.
func (h *WarmImageCacheHandler) ValidatePayload(payload []byte) ([]byte, error) {
	if len(payload) == 0 {
		return nil, errors.New(errImageCacheWarmupPayloadRequired)
	}

	var req WarmImageCachePayload
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, fmt.Errorf(errInvalidImageCacheWarmupPayload, err)
	}

	req.Quality = strings.ToLower(strings.TrimSpace(req.Quality))
	if req.Quality != imageQualityLow &&
		req.Quality != imageQualityMedium &&
		req.Quality != imageQualityHigh {
		return nil, errors.New(errInvalidImageCacheWarmupQuality)
	}

	return json.Marshal(req)
}

type warmupCounters struct {
	processed int
	cached    int
	generated int
	failed    int
}

// Execute serially converts all managed images to WebP cache entries.
func (h *WarmImageCacheHandler) Execute(ctx context.Context, payload []byte) (*contracts.TaskResultDTO, error) {
	normalizedPayload, err := h.ValidatePayload(payload)
	if err != nil {
		logger.WarnF(ctx, "图片缓存预热参数无效: %v", err)
		return nil, err
	}

	var req WarmImageCachePayload
	if err := json.Unmarshal(normalizedPayload, &req); err != nil {
		return nil, fmt.Errorf(errParseImageCacheWarmupPayload, err)
	}

	logger.InfoF(ctx, "等待获取图片缓存预热执行锁，质量: %s", req.Quality)
	warmImageCacheMu.Lock()
	defer warmImageCacheMu.Unlock()

	const batchSize = 50
	var lastID uint64
	var totals warmupCounters

	logger.InfoF(ctx, "开始串行预热图片压缩缓存，质量: %s，每批: %d", req.Quality, batchSize)

	db := shared.GetDB(ctx)
	if db == nil {
		return nil, errors.New("database service not available")
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("image cache warmup canceled: %w", err)
		}

		var uploads []models.Upload
		if err := db.
			Where("id > ? AND status != ? AND (LOWER(mime_type) LIKE ? OR LOWER(extension) IN ?)",
				lastID,
				models.UploadStatusDeleted,
				"image/%",
				[]string{"jpg", "jpeg", "png", "webp", "gif"},
			).
			Order("id ASC").
			Limit(batchSize).
			Find(&uploads).Error; err != nil {
			logger.ErrorF(ctx, "查询图片上传记录失败: %v", err)
			return nil, fmt.Errorf(shared.ErrQueryImagesForCacheWarmup, err)
		}
		if len(uploads) == 0 {
			break
		}

		batchGenerated := 0
		batchCached := 0
		batchFailed := 0
		for i := range uploads {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("image cache warmup canceled: %w", err)
			}

			upload := &uploads[i]
			totalProcessed++
			lastID = upload.ID

			_, cacheHit, err := EnsureCompressedImageCache(ctx, upload, req.Quality)
			if err != nil {
				totalFailed++
				batchFailed++
				if totalFailed <= maxFailureLogs {
					logger.WarnF(ctx, "图片处理失败 [ID:%d]: %v", upload.ID, err)
				}
				continue
			}
			if cacheHit {
				totalCached++
				batchCached++
				continue
			}
			totalGenerated++
			batchGenerated++
		}

		logger.InfoF(
			ctx,
			"Batch completed, last ID: %d, generated: %d, hits: %d, failed: %d",
			lastID,
			batchGenerated,
			batchCached,
			batchFailed,
		)
	}

	msg := fmt.Sprintf(
		"Image cache warmup completed; processed %d, generated %d, hits %d, failed %d",
		totals.processed,
		totals.generated,
		totals.cached,
		totals.failed,
	)
	logger.InfoF(ctx, "%s", msg)
	return &contracts.TaskResultDTO{Message: msg}, nil
}

func warmImageCacheBatch(
	ctx context.Context,
	uploads []model.Upload,
	quality string,
	totals *warmupCounters,
) (uint64, error) {
	const maxFailureLogs = 5
	var lastID uint64
	var batch warmupCounters

	for i := range uploads {
		if err := ctx.Err(); err != nil {
			return lastID, fmt.Errorf("image cache warmup canceled: %w", err)
		}

		upload := &uploads[i]
		totals.processed++
		lastID = upload.ID

		_, cacheHit, err := ensureCompressedImageCache(ctx, upload, quality)
		if err != nil {
			totals.failed++
			batch.failed++
			if totals.failed <= maxFailureLogs {
				task.AppendLog(ctx, "Failed to process image [ID:%d]: %v", upload.ID, err)
			}
			continue
		}
		if cacheHit {
			totals.cached++
			batch.cached++
			continue
		}
		totals.generated++
		batch.generated++
	}

	task.AppendLog(
		ctx,
		"Batch completed, last ID: %d, generated: %d, hits: %d, failed: %d",
		lastID,
		batch.generated,
		batch.cached,
		batch.failed,
	)
	return lastID, nil
}

// RegisterTasks registers upload domain async task handlers and metadata.
func RegisterTasks() {
	task.RegisterAll(
		task.Definition{Type: StorageMigrationTask, Handler: &MigrationHandler{}, Meta: StorageMigrationMeta},
		task.Definition{Type: SystemCleanupTask, Handler: &SystemCleanupHandler{}, Meta: SystemCleanupMeta},
		task.Definition{Type: WarmImageCacheTask, Handler: &WarmImageCacheHandler{}, Meta: WarmImageCacheMeta},
		task.Definition{Type: RebuildUploadStatsTask, Handler: &RebuildUploadStatsHandler{}, Meta: RebuildUploadStatsMeta},
	)
}
