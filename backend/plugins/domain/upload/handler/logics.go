// Copyright 2026 Arctel.net
// SPDX-License-Identifier: Apache-2.0

package upload

import (
	"Wavelet/plugins/domain/upload/ingest"
	"Wavelet/plugins/domain/upload/models"
	"Wavelet/plugins/domain/upload/repository"
	"context"
	"sort"
)

func listUploadFiles(ctx context.Context, filter repository.UploadListFilter) (int64, []models.Upload, error) {
	return repository.ListUploads(ctx, filter)
}

func listMyUploadFiles(ctx context.Context, userID uint64, filter repository.UploadListFilter) (int64, []models.Upload, error) {
	filter.UserID = userID
	return repository.ListUploads(ctx, filter)
}

func softDeleteUpload(ctx context.Context, uploadID uint64) (models.Upload, error) {
	return ingest.Remove(ctx, uploadID)
}

func softDeleteOwnedUpload(ctx context.Context, userID, uploadID uint64) (models.Upload, error) {
	return ingest.RemoveOwned(ctx, userID, uploadID)
}

type multipartUploadInput struct {
	UserID        uint64
	FileName      string
	ReportedSize  int64
	HeaderMIME    string
	Reader        io.Reader
	UploadType    string
	AccessModeRaw string
	MetadataRaw   string
	UserAgent     string
	ClientIP      string
}

type batchArchiveEntry struct {
	Upload      model.Upload
	ArchiveName string
}

func processMultipartUpload(ctx context.Context, input multipartUploadInput) (model.Upload, error) {
	if input.ReportedSize > maxUploadSize {
		return model.Upload{}, badRequestError(errGenericFileTooLarge)
	}

	origName := input.FileName
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(origName), "."))
	if ext == "" {
		ext = "bin"
	}

func updateOwnedUpload(ctx context.Context, userID, uploadID uint64, input updateMyUploadInput) (models.Upload, error) {
	u, err := repository.GetActiveUploadByID(ctx, uploadID)
	if err != nil {
		return models.Upload{}, err
	}
	if u.UserID != userID {
		return models.Upload{}, ingest.ErrForbidden
	}

	updates := make(map[string]any)
	if req.FileName != "" {
		updates["file_name"] = req.FileName
	}
	if req.AccessMode != nil {
		updates["access_mode"] = *req.AccessMode
	}
	if err := repository.UpdateUpload(ctx, &u, updates); err != nil {
		return models.Upload{}, err
	}
	if name, ok := updates["file_name"].(string); ok {
		u.FileName = name
	}
	if mode, ok := updates["access_mode"].(int); ok {
		u.AccessMode = mode
	}
	return u, nil
}

func listUploadsForBatchDownload(ctx context.Context, ids []uint64) ([]models.Upload, error) {
	return repository.ListUploadsByIDs(ctx, ids)
}

func loadUploadStats(ctx context.Context) ([]models.UploadStat, error) {
	return repository.ListUploadStats(ctx)
}

func isRecordNotFound(err error) bool {
	return repository.IsRecordNotFound(err)
}
