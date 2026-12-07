// Copyright 2026 Arctel.net
// SPDX-License-Identifier: AGPL-3.0-only

package driver_asynq_worker

import (
	"Wavelet/core/contracts"
	"Wavelet/pkg/idgen"
	"Wavelet/pkg/logger"
	"Wavelet/pkg/util"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/hibiken/asynq"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	otel_trace "Wavelet/pkg/trace"
)

var (
	handlerRegistryMutex sync.RWMutex
	handlerRegistry      = make(map[string]TaskHandler)

	completedHandlersMutex sync.RWMutex
	taskCompletedHandlers  []CompletedHandler
)

// CompletedHandler is called when a task execution completes.
type CompletedHandler func(ctx context.Context, execution *TaskExecution, result *TaskResult, execErr error)

// OnTaskCompleted registers a handler for task completion events.
// Handlers must be registered during application bootstrap before processing tasks.
func OnTaskCompleted(handler CompletedHandler) {
	completedHandlersMutex.Lock()
	defer completedHandlersMutex.Unlock()
	taskCompletedHandlers = append(taskCompletedHandlers, handler)
	completedMu.Unlock()
}

// RegisterHandler 注册任务处理器
// 传入任务类型标识（对应 AsynqTask 常量）和 TaskHandler 实现
func RegisterHandler(asynqTaskType string, handler TaskHandler) {
	handlerRegistryMutex.Lock()
	defer handlerRegistryMutex.Unlock()
	handlerRegistry[asynqTaskType] = handler
	handlerMu.Unlock()
}

// getHandler 获取已注册的处理器
func getHandler(asynqTaskType string) (TaskHandler, bool) {
	handlerRegistryMutex.RLock()
	defer handlerRegistryMutex.RUnlock()
	h, ok := handlerRegistry[asynqTaskType]
	handlerMu.RUnlock()
	return h, ok
}

// ValidateAndNormalizePayload 校验并标准化任务参数。
// 如果 Handler 实现了 PayloadValidator，调用其 ValidatePayload 方法；
// 否则直接返回原始 payload。
func ValidateAndNormalizePayload(asynqTaskType string, payload []byte) ([]byte, error) {
	handler, ok := getHandler(asynqTaskType)
	if !ok {
		return payload, nil
	}
	if validator, ok := handler.(PayloadValidator); ok {
		return validator.ValidatePayload(payload)
	}
	return payload, nil
}

// contextKey 用于 context 存取 taskID
type contextKey string

const (
	taskIDKey contextKey = "task_execution_task_id"

	traceEnvelopeVersion = 1
)

type traceEnvelope struct {
	WaveletTraceEnvelope bool              `json:"_wavelet_trace_envelope"`
	Version              int               `json:"version"`
	TraceContext         map[string]string `json:"trace_context,omitempty"`
	Payload              []byte            `json:"payload"`
}

// withTaskID 将 taskID 注入 context
func withTaskID(ctx context.Context, taskID string) context.Context {
	return context.WithValue(ctx, taskIDKey, taskID)
}

// GetTaskID 从 context 中获取 taskID
func GetTaskID(ctx context.Context) string {
	if v, ok := ctx.Value(taskIDKey).(string); ok {
		return v
	}
	return ""
}

// IsFinalAttempt 判断当前任务执行是否为最后一次重试尝试（若再次失败即为最终失败）
func IsFinalAttempt(ctx context.Context) bool {
	retryCount, hasRetryCount := asynq.GetRetryCount(ctx)
	maxRetry, hasMaxRetry := asynq.GetMaxRetry(ctx)
	if !hasRetryCount || !hasMaxRetry {
		return true
	}
	return retryCount >= maxRetry
}

// AppendLog 追加日志到任务执行记录
// 在 TaskHandler.Execute 中调用，日志会自动追加到 TaskExecution.Log 字段
func AppendLog(ctx context.Context, format string, args ...interface{}) {
	taskID := GetTaskID(ctx)
	if taskID == "" {
		// 上下文中没有 taskID，降级到普通日志
		logger.InfoF(ctx, format, args...)
		return
	}

	logLine := fmt.Sprintf(format, args...)
	if err := appendTaskExecutionLog(ctx, taskID, logLine); err != nil {
		logger.ErrorF(ctx, "[TaskExecutor] 追加任务日志失败 taskID=%s: %v", taskID, err)
	}
}

// DispatchTask 下发任务（创建 TaskExecution 记录 → 入队 Asynq）
func DispatchTask(ctx context.Context, taskType string, payload []byte, triggeredBy string) (string, error) {
	meta := GetTaskMeta(taskType)
	if meta == nil {
		return "", fmt.Errorf(errUnknownTaskType, taskType)
	}

	taskID := generateTaskID(taskType, triggeredBy)

	// 创建任务执行记录
	execution := &TaskExecution{
		TaskID:      taskID,
		TaskType:    meta.AsynqTask,
		TaskName:    meta.Name,
		Status:      TaskExecutionStatusPending,
		Retryable:   meta.Retryable,
		MaxRetry:    meta.MaxRetry,
		RetryCount:  0,
		Payload:     string(payload),
		TriggeredBy: triggeredBy,
	}

	if err := createTaskExecution(ctx, execution); err != nil {
		return "", fmt.Errorf(errCreateTaskExecutionFailed, err)
	}

	// 入队 Asynq
	taskInfo := asynq.NewTask(meta.AsynqTask, injectTaskTraceContext(ctx, payload))
	if _, err := GetAsynqClient().Enqueue(
		taskInfo,
		asynq.TaskID(taskID),
		asynq.MaxRetry(meta.MaxRetry),
		asynq.Queue(meta.Queue),
	); err != nil {
		// 入队失败，更新执行记录状态
		execution.Status = TaskExecutionStatusFailed
		execution.ErrorMessage = fmt.Sprintf("入队失败: %v", err)
		now := time.Now()
		execution.StartedAt = &now
		execution.FinishedAt = &now
		_ = updateTaskExecution(ctx, execution)
		return "", fmt.Errorf(errTaskEnqueueFailed, err)
	}

	if err := appendTaskExecutionLog(ctx, taskID, fmt.Sprintf("[系统] 任务已成功入队，等待调度执行 (队列: %s, 最大重试次数: %d)", meta.Queue, meta.MaxRetry)); err != nil {
		logger.ErrorF(ctx, "[TaskExecutor] 追加入队日志失败 taskID=%s: %v", taskID, err)
	}

	return taskID, nil
}

// RetryTask 重试失败的任务
func RetryTask(ctx context.Context, id uint64) (string, error) {
	execution, err := getTaskExecutionByID(ctx, id)
	if err != nil {
		return "", &RetryError{Err: fmt.Errorf(errTaskExecutionNotFound, err), NotFound: true}
	}

	if execution.Status != TaskExecutionStatusFailed {
		return "", fmt.Errorf(errRetryOnlyFailedTask, execution.Status)
	}

	if !execution.Retryable {
		return "", &RetryError{Err: errors.New(errTaskNotRetryable)}
	}

	newTaskID := generateRetryTaskID(execution.TaskID, execution.RetryCount+1)

	// 创建新的执行记录
	newExecution := &TaskExecution{
		TaskID:      newTaskID,
		TaskType:    execution.TaskType,
		TaskName:    execution.TaskName,
		Status:      TaskExecutionStatusPending,
		Retryable:   execution.Retryable,
		MaxRetry:    execution.MaxRetry,
		RetryCount:  execution.RetryCount + 1,
		Payload:     execution.Payload,
		TriggeredBy: contracts.TaskTriggerRetry,
	}

	if err := createTaskExecution(ctx, newExecution); err != nil {
		return "", fmt.Errorf(errCreateRetryExecutionFailed, err)
	}

	meta := GetTaskMeta(execution.TaskType)
	queueName := QueueDefault
	var timeout time.Duration
	if meta := GetTaskMetaByAsynqTask(execution.TaskType); meta != nil {
		queueName = meta.Queue
		timeout = meta.Timeout
	}

	// 入队 Asynq
	taskInfo := asynq.NewTask(execution.TaskType, injectTaskTraceContext(ctx, []byte(execution.Payload)))
	if _, err := GetAsynqClient().Enqueue(
		taskInfo,
		asynq.TaskID(execution.TaskID),
		asynq.MaxRetry(execution.MaxRetry),
		asynq.Queue(queueName),
		asynq.Timeout(timeout),
	); err != nil {
		newExecution.Status = TaskExecutionStatusFailed
		newExecution.ErrorMessage = fmt.Sprintf("重试入队失败: %v", err)
		now := time.Now()
		newExecution.StartedAt = &now
		newExecution.FinishedAt = &now
		_ = updateTaskExecution(ctx, newExecution)
		return "", fmt.Errorf(errRetryTaskEnqueueFailed, err)
	}

	if err := appendTaskExecutionLog(ctx, newTaskID, fmt.Sprintf("[系统] 手动触发重试，已重新创建任务并入队 (原任务ID: %s, 重试次数: %d/%d)", execution.TaskID, execution.RetryCount+1, execution.MaxRetry)); err != nil {
		logger.ErrorF(ctx, "[TaskExecutor] 追加重试日志失败 taskID=%s: %v", newTaskID, err)
	}
	return nil
}

// NewScheduledTask carries the log policy separately from the task payload.
func NewScheduledTask(taskType string, payload []byte, hideSuccessLog bool) *asynq.Task {
	if hideSuccessLog {
		return asynq.NewTaskWithHeaders(taskType, payload, map[string]string{hideSuccessLogHeader: "true"})
	}
	return asynq.NewTask(taskType, payload)
}

func hasHideSuccessLogHeader(t *asynq.Task) bool {
	if t == nil {
		return false
	}
	_, ok := t.Headers()[hideSuccessLogHeader]
	return ok
}

// ProcessTask Asynq 实际调用的统一处理函数
// Worker 注册时统一使用此函数，内部自动分发到对应的 TaskHandler
func ProcessTask(ctx context.Context, t *asynq.Task) error {
	taskPayload := t.Payload()
	ctx, taskPayload, hasRemoteTraceContext := extractTaskTraceContext(ctx, taskPayload)

	var taskID string
	if rw := t.ResultWriter(); rw != nil {
		taskID = rw.TaskID()
	}

	ctx, span := otel_trace.Start(ctx, "TaskProcess_"+t.Type(), trace.WithSpanKind(trace.SpanKindConsumer))
	defer span.End()

	span.SetAttributes(
		attribute.String("task.type", t.Type()),
		attribute.Int("task.payload_size", len(taskPayload)),
		attribute.Bool("task.trace_context_propagated", hasRemoteTraceContext),
		attribute.String("task.id", taskID),
	)

	taskID := t.ResultWriter().TaskID()

	// 注入 taskID 到 context，并把原始 asynq.Task 交给适配器 Handler。
	ctx = withTaskID(ctx, taskID)
	ctx = context.WithValue(ctx, asynqTaskCtxKey{}, t)

	handler, ok := getHandler(t.Type())
	if !ok {
		err := fmt.Errorf(errUnregisteredTaskHandler, t.Type())
		logger.ErrorF(ctx, "[TaskExecutor] %v", err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}

	// 加载或动态创建执行记录。无 DB 时仍执行业务 Handler，避免测试/精简拓扑 panic。
	var execution *TaskExecution
	now := time.Now()
	if getDB(ctx) != nil {
		var err error
		execution, err = getOrCreateTaskExecution(ctx, taskID, t, taskPayload, now)
		if err == nil {
			updateExecutionOnStart(ctx, execution, now)
		}
	}

	if execution != nil {
		AppendLog(ctx, "[System] Starting asynchronous task [name: %s, type: %s], retry: %d/%d",
			execution.TaskName, t.Type(), execution.RetryCount, execution.MaxRetry)
	}

	start := time.Now()
	result, execErr := executeHandlerSafely(ctx, handler, taskPayload)
	duration := time.Since(start)
	finishTime := time.Now()

	completeTaskExecution(ctx, execution, t.Type(), duration, finishTime, result, execErr, span, hideSuccessLog)

	if execution == nil && execErr != nil {
		span.SetStatus(codes.Error, execErr.Error())
	}

	return execErr
}

func executeHandlerSafely(ctx context.Context, handler TaskHandler, payload []byte) (result *TaskResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			logger.ErrorF(ctx, "[TaskExecutor] task handler panicked: %v", r)
			err = fmt.Errorf("task panicked: %v", r)
		}
	}()
	return handler.Execute(ctx, payload)
}

func injectTaskTraceContext(ctx context.Context, payload []byte) []byte {
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	if len(carrier) == 0 {
		return payload
	}

	envelope := traceEnvelope{
		WaveletTraceEnvelope: true,
		Version:              traceEnvelopeVersion,
		TraceContext:         map[string]string(carrier),
		Payload:              payload,
	}
	data, err := json.Marshal(envelope)
	if err != nil {
		logger.ErrorF(ctx, "[TaskExecutor] Failed to serialize task trace context: %v", err)
		return payload
	}
	return data
}

func extractTaskTraceContext(ctx context.Context, payload []byte) (context.Context, []byte, bool) {
	var envelope traceEnvelope
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return ctx, payload, false
	}
	if !envelope.WaveletTraceEnvelope || envelope.Version != traceEnvelopeVersion {
		return ctx, payload, false
	}
	if len(envelope.TraceContext) == 0 {
		return ctx, envelope.Payload, false
	}

	extractedCtx := otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier(envelope.TraceContext))
	return extractedCtx, envelope.Payload, true
}

func updateExecutionOnStart(ctx context.Context, execution *TaskExecution, now time.Time) {
	if execution == nil {
		return
	}
	dirty := false
	if retryCount, hasRetry := asynq.GetRetryCount(ctx); hasRetry && execution.RetryCount != retryCount {
		execution.RetryCount = retryCount
		dirty = true
	}
	if execution.Status != TaskExecutionStatusRunning {
		execution.Status = TaskExecutionStatusRunning
		execution.StartedAt = &now
		dirty = true
	}
	if dirty {
		if updateErr := updateTaskExecution(ctx, execution); updateErr != nil {
			logger.ErrorF(ctx, "[TaskExecutor] 更新执行状态失败 taskID=%s: %v", execution.TaskID, updateErr)
		}
	}
}

// getOrCreateTaskExecution 获取已有的任务执行记录，如果不存在则针对已知任务类型动态创建记录
func getOrCreateTaskExecution(ctx context.Context, taskID string, t *asynq.Task, payload []byte, now time.Time) (*TaskExecution, error) {
	execution, err := getTaskExecutionByTaskID(ctx, taskID)
	if err == nil {
		return execution, nil
	}

	meta := GetTaskMetaByAsynqTask(taskType)
	if meta == nil {
		return nil
	}

	execution = &TaskExecution{
		TaskID:      taskID,
		TaskType:    meta.AsynqTask,
		TaskName:    meta.Name,
		Status:      TaskExecutionStatusRunning,
		Retryable:   meta.Retryable,
		MaxRetry:    meta.MaxRetry,
		RetryCount:  retryCount,
		Payload:     string(payload),
		TriggeredBy: contracts.TaskTriggerSchedule,
		StartedAt:   &now,
	}

	if createErr := createTaskExecution(ctx, execution); createErr != nil {
		logger.ErrorF(ctx, "[TaskExecutor] 动态创建执行记录失败 taskID=%s: %v", taskID, createErr)
		return nil, createErr
	}

	return execution
}

// completeTaskExecution 完成并更新任务执行记录的状态和执行结果
func completeTaskExecution(ctx context.Context, execution *TaskExecution, t *asynq.Task, duration time.Duration, finishTime time.Time, result *TaskResult, execErr error, span trace.Span) {
	if execution == nil {
		return
	}

	execution.Duration = duration.Milliseconds()
	execution.FinishedAt = &finishTime
	if hideSuccessLog || ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), taskCompletionTimeout)
		defer cancel()
	}

	if execErr != nil {
		handleFailedTask(ctx, execution, taskType, duration, execErr, span)
	} else {
		handleSuccessfulTask(ctx, execution, taskType, duration, result, hideSuccessLog)
	}

	if err := updateTaskExecution(ctx, execution); err != nil {
		logger.ErrorF(ctx, "[TaskExecutor] 更新执行记录失败 taskID=%s: %v", execution.TaskID, err)
	}
	if shouldFlushTaskExecutionLog(ctx, execErr) {
		if err := flushTaskExecutionLog(ctx, execution.TaskID); err != nil {
			logger.ErrorF(ctx, "[TaskExecutor] 持久化任务日志失败 taskID=%s: %v", execution.TaskID, err)
		}
	}
}

func finishFailureOnlyTaskLog(ctx context.Context, execution *model.TaskExecution, execErr error) {
	if execErr == nil {
		if err := DiscardTaskExecutionLog(ctx, execution.TaskID); err != nil {
			logger.ErrorF(ctx, "[TaskExecutor] Failed to discard task log taskID=%s: %v", execution.TaskID, err)
		}
		return
	}
	if !shouldFlushTaskExecutionLog(ctx, execErr) {
		return
	}
	if err := CreateTaskExecution(ctx, execution); err != nil {
		logger.ErrorF(ctx, "[TaskExecutor] Failed to create failed execution record taskID=%s: %v", execution.TaskID, err)
		return
	}
	flushTaskExecutionLog(ctx, execution.TaskID)
}

func flushTaskExecutionLog(ctx context.Context, taskID string) {
	if err := FlushTaskExecutionLog(ctx, taskID); err != nil {
		logger.ErrorF(ctx, "[TaskExecutor] Failed to persist task log taskID=%s: %v", taskID, err)
	}
}

func notifyTaskCompleted(ctx context.Context, execution *TaskExecution, result *TaskResult, execErr error) {
	completedHandlersMutex.RLock()
	defer completedHandlersMutex.RUnlock()

	if len(taskCompletedHandlers) == 0 {
		return
	}

	asyncCtx := context.WithoutCancel(ctx)
	for _, handler := range taskCompletedHandlers {
		h := handler
		util.Go(func() {
			h(asyncCtx, execution, result, execErr)
		})
	}
}

func shouldFlushTaskExecutionLog(ctx context.Context, execErr error) bool {
	if isTerminalTaskExecutionError(execErr) {
		return true
	}

	retryCount, hasRetryCount := asynq.GetRetryCount(ctx)
	maxRetry, hasMaxRetry := asynq.GetMaxRetry(ctx)
	if !hasRetryCount || !hasMaxRetry {
		return true
	}
	return retryCount >= maxRetry
}

func isTerminalTaskExecutionError(execErr error) bool {
	return execErr == nil || errors.Is(execErr, asynq.SkipRetry)
}

func handleFailedTask(ctx context.Context, execution *TaskExecution, t *asynq.Task, duration time.Duration, execErr error, span trace.Span) {
	execution.Status = TaskExecutionStatusFailed
	execution.ErrorMessage = execErr.Error()
	logger.ErrorF(ctx, "[TaskExecutor] Task processing failed Type: %s TaskID: %s Duration: %d ms Error: %v", taskType, execution.TaskID, duration.Milliseconds(), execErr)
	span.SetStatus(codes.Error, execErr.Error())
	span.RecordError(execErr)

	AppendLog(ctx, "[System] Task failed; duration: %d ms, error: %v", duration.Milliseconds(), execErr)
}

func handleSuccessfulTask(ctx context.Context, execution *TaskExecution, t *asynq.Task, duration time.Duration, result *TaskResult) {
	execution.Status = TaskExecutionStatusSucceeded
	execution.ErrorMessage = "" // 清除历史重试失败遗留的错误信息
	if result != nil {
		execution.Result = result.Message
		if result.Detail != "" {
			execution.Result = fmt.Sprintf("%s\n%s", result.Message, result.Detail)
		}
	}
	logger.InfoF(ctx, "[TaskExecutor] Task processing completed Type: %s TaskID: %s Duration: %d ms", taskType, execution.TaskID, duration.Milliseconds())
	if hideSuccessLog {
		return
	}

	resultMsg := "Succeeded"
	if result != nil {
		resultMsg = result.Message
	}
	AppendLog(ctx, "[System] Task succeeded; duration: %d ms, result: %s", duration.Milliseconds(), resultMsg)
}

// generateTaskID 生成任务 ID
func generateTaskID(taskType, triggeredBy string) string {
	return fmt.Sprintf("%s_%s_%d", triggeredBy, taskType, idgen.NextUint64ID())
}

// generateRetryTaskID 生成重试任务 ID
func generateRetryTaskID(originalTaskID string, retryCount int) string {
	return fmt.Sprintf("retry_%d_%s", retryCount, originalTaskID)
}

// ExecutionID returns the persisted execution ID associated with a dispatched task.
func ExecutionID(ctx context.Context, taskID string) (uint64, error) {
	execution, err := GetTaskExecutionByTaskID(ctx, taskID)
	if err != nil {
		return 0, err
	}
	return execution.ID, nil
}
