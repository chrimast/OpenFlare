// Copyright 2026 Arctel.net
// SPDX-License-Identifier: AGPL-3.0-only

package upload

import (
	"Wavelet/core/contracts"
	"Wavelet/pkg/logger"
	"Wavelet/pkg/response"
	"Wavelet/plugins/domain/upload/filesrv"
	"Wavelet/plugins/domain/upload/ingest"
	"Wavelet/plugins/domain/upload/models"
	"Wavelet/plugins/domain/upload/shared"
	"Wavelet/plugins/domain/upload/util"
	"archive/zip"
	"bufio"
	"context"
	"io"
	"net/http"
	"net/url"

	"Wavelet/pkg/ginutil"

	"github.com/gin-gonic/gin"

	uploadstorage "Wavelet/plugins/domain/upload/storage"
)

// UploadFile 通用上传文件接口
// @Summary 上传文件
// @Description 支持各种类型的通用文件上传，支持自动文件类型检测、哈希计算与“秒传”去重
// @Tags upload
// @Accept multipart/form-data
// @Produce json
// @Param file formData file true "要上传的文件"
// @Param type formData string false "业务分类 (例如: avatar, attachment, doc，默认为 generic)"
// @Param metadata formData string false "额外的 JSON 格式元数据"
// @Security SessionCookie
// @Success 200 {object} response.Any{data=models.Upload} "上传成功"
// @Failure 400 {object} response.Any "请求参数错误或文件受限"
// @Failure 401 {object} response.Any "未登录"
// @Failure 500 {object} response.Any "内部错误"
// @Router /api/v1/upload [post]
func UploadFile(c *gin.Context) {
	setFileSecurityHeaders(c)
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxUploadSize)

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, MaxUploadSize)

	currUser, _ := ginutil.GetFromContext[*contracts.UserDTO](c, contracts.AuthUserObjKey)
	ctx := c.Request.Context()

	header, err := c.FormFile("file")
	if err != nil {
		response.AbortBadRequest(c, errNoFileSelected)
		return
	}

	file, err := header.Open()
	if err != nil {
		response.AbortBadRequest(c, errOpenFileFailed)
		return
	}
	defer func() { _ = file.Close() }()

	if header.Size > MaxUploadSize {
		response.AbortBadRequest(c, ErrGenericFileTooLarge)
		return
	}

	origName := header.Filename
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(origName), "."))
	if ext == "" {
		ext = "bin"
	}

	hashWriter := sha256.New()
	var buf bytes.Buffer
	size, err := io.Copy(&buf, io.TeeReader(file, hashWriter))
	if err != nil {
		response.AbortBadRequest(c, ErrProcessFileFailed)
		return
	}

	fileHash := hex.EncodeToString(hashWriter.Sum(nil))
	mimeType := detectMimeType(&buf, header, size)

	if IsImageExtension(ext) && !strings.HasPrefix(mimeType, "image/") {
		response.AbortBadRequest(c, ErrFileContentExtensionMismatch)
		return
	}

	uploadType := c.DefaultPostForm("type", "generic")

	accessMode, errMsg := resolveUploadAccessMode(c, uploadType)
	if errMsg != "" {
		response.AbortBadRequest(c, errMsg)
		return
	}

	meta, errMsg := parseUploadMetadata(c, mimeType)
	if errMsg != "" {
		response.AbortBadRequest(c, errMsg)
		return
	}

	result, err := Ingest(ctx, IngestRequest{
		UserID:     currUser.ID,
		Reader:     bytes.NewReader(buf.Bytes()),
		Size:       size,
		FileName:   origName,
		MimeType:   mimeType,
		Extension:  ext,
		Hash:       fileHash,
		Type:       uploadType,
		AccessMode: &accessMode,
		Metadata:   meta,
		Policy:     PolicyDedupNewRecord,
	})
	if err != nil {
		abortUploadError(c, err)
		return
	}

	c.JSON(http.StatusOK, response.OK(uploaded))
}

// DownloadFile 通用单文件下载接口
// @Summary 下载单文件
// @Description 根据文件 ID 获取文件，以附件形式 (Attachment) 强制开启客户端浏览器下载
// @Tags admin
// @Produce octet-stream
// @Param id path string true "文件 ID"
// @Param quality query string false "图片质量 (low, medium, high, origin)，默认为 origin"
// @Security SessionCookie
// @Success 200 {file} file "成功下载文件"
// @Failure 400 {object} response.Any "参数错误"
// @Failure 401 {object} response.Any "未登录或无访问权限"
// @Failure 404 {object} response.Any "文件不存在"
// @Failure 500 {object} response.Any "服务内部错误"
// @Router /api/v1/admin/uploads/download/{id} [get]
func DownloadFile(c *gin.Context) {
	setFileSecurityHeaders(c)

	uploadID, ok := httpx.PositiveUint64Param(c, "id", errInvalidFileID)
	if !ok {
		return
	}

	upload, err := resolveUploadForServe(c.Request.Context(), uploadID, newRequestViewerResolver(c))
	if err != nil {
		if filesrv.AbortUploadRecordError(c, err) {
			return
		}
		response.AbortBadRequest(c, ErrQueryUploadRecordFailed)
		return
	}

	if err := filesrv.CheckFileAccessPermission(c, upload); err != nil {
		response.AbortUnauthorized(c, shared.ErrUnauthorized)
		return
	}

	fileName := upload.FileName
	quality := NormalizeImageQuality(c.Query("quality"))
	isImage := strings.HasPrefix(strings.ToLower(upload.MimeType), "image/") || IsImageExtension(strings.ToLower(upload.Extension))

	if quality != ImageQualityOrigin && isImage {
		ext := filepath.Ext(fileName)
		if ext != "" {
			fileName = strings.TrimSuffix(fileName, ext) + ".webp"
		} else {
			fileName += ".webp"
		}
	}

	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", url.PathEscape(fileName)))
	filesrv.ServeUpload(c, upload)
}

// BatchDownloadFiles 批量打包 ZIP 下载接口
// @Summary 批量打包下载
// @Description 传入多个文件 ID，后台实时将其打包压缩为 ZIP 流并输出，自动处理文件名重复冲突
// @Tags admin
// @Accept json
// @Produce octet-stream
// @Param request body upload.batchDownloadRequest true "包含文件 ID 数组 of string 的请求体"
// @Security SessionCookie
// @Success 200 {file} file "成功下载打包后的 ZIP"
// @Failure 400 {object} response.Any "参数错误"
// @Failure 500 {object} response.Any "打包失败"
// @Router /api/v1/admin/uploads/download/batch [post]
func BatchDownloadFiles(c *gin.Context) {
	ctx := c.Request.Context()

	var req batchDownloadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.AbortBadRequest(c, errInvalidBatchDownloadRequest)
		return
	}

	entries, err := prepareBatchDownloadEntries(ctx, req.IDs, newRequestViewerResolver(c))
	if err != nil {
		abortUploadError(c, err)
		return
	}

	streamBatchArchive(ctx, c, entries)
}

func streamBatchArchive(ctx context.Context, c *gin.Context, entries []batchArchiveEntry) {
	c.Header("Content-Type", "application/zip")
	c.Header("Content-Disposition", "attachment; filename=\"batch_download.zip\"")

	bufferedWriter := bufio.NewWriter(c.Writer)
	zipWriter := zip.NewWriter(bufferedWriter)
	defer func() {
		if err := zipWriter.Close(); err != nil {
			logger.WarnF(ctx, "Failed to close batch download ZIP writer: %v", err)
		}
		if err := bufferedWriter.Flush(); err != nil {
			logger.WarnF(ctx, "Failed to flush batch download ZIP stream: %v", err)
		}
	}()

	for _, entry := range entries {
		zipFileEntry, err := zipWriter.Create(entry.ArchiveName)
		if err != nil {
			logger.ErrorF(ctx, "Failed to add ZIP entry [%s]: %v", entry.ArchiveName, err)
			continue
		}

		obj, err := openStoredObject(ctx, &entry.Upload)
		if err != nil {
			logger.ErrorF(ctx, "Failed to read file while creating archive: %v", err)
			continue
		}

		_, copyErr := io.Copy(zipFileEntry, obj.Body)
		if closeErr := obj.Body.Close(); closeErr != nil {
			logger.WarnF(ctx, "Failed to close stored object [%s]: %v", entry.ArchiveName, closeErr)
		}
		if copyErr != nil {
			logger.ErrorF(ctx, "Failed to write ZIP stream: %v", copyErr)
		}
	}
}

func requireCurrentUser(c *gin.Context) (*identity.User, bool) {
	currUser, ok := oauth.GetFromContext[*identity.User](c, oauth.UserObjKey)
	if !ok || currUser == nil {
		response.AbortUnauthorized(c, appshared.UnAuthorized)
		return nil, false
	}
	return currUser, true
}

func newRequestViewerResolver(c *gin.Context) func() *identity.User {
	var (
		resolved bool
		viewer   *identity.User
	)
	return func() *identity.User {
		if resolved {
			return viewer
		}
		return 0, ""
	}

	accessMode, err := strconv.Atoi(accessModeStr)
	if err != nil || (accessMode != 0 && accessMode != 1) {
		return 0, shared.ErrInvalidAccessModeParam
	}
	return accessMode, ""
}

func parseUploadMetadata(c *gin.Context, mimeType string) (models.UploadMetadata, string) {
	var meta models.UploadMetadata
	metadataStr := c.DefaultPostForm("metadata", "")
	if metadataStr != "" {
		if err := json.Unmarshal([]byte(metadataStr), &meta); err != nil {
			return meta, ErrInvalidMetadataJSON
		}
		u, err := oauth.GetUserFromRequest(c)
		if err == nil {
			viewer = u
		}
		return viewer
	}
}

func setFileSecurityHeaders(c *gin.Context) {
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "sandbox")
}
