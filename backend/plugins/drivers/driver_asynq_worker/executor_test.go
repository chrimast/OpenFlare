// Copyright 2026 Arctel.net
// SPDX-License-Identifier: Elastic-2.0

package driver_asynq_worker

import (
	"Wavelet/pkg/idgen"
	"Wavelet/pkg/testhelper"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

func init() {
	_ = idgen.Init(1)
}

type mockDBService struct {
	db *gorm.DB
}

func (m *mockDBService) GORM() *gorm.DB {
	return m.db
}

func (m *mockDBService) DB(ctx context.Context) *gorm.DB {
	return m.db.WithContext(ctx)
}

func (m *mockDBService) Named(_ string) *gorm.DB {
	return m.db
}

// mockHandler 用于测试的模拟任务处理器
type mockHandler struct {
	executeFunc func(ctx context.Context, payload []byte) (*TaskResult, error)
}

func (h *mockHandler) Execute(ctx context.Context, payload []byte) (*TaskResult, error) {
	if h.executeFunc != nil {
		return h.executeFunc(ctx, payload)
	}
	return &TaskResult{Message: "mock success"}, nil
}

// successHandler 返回成功的处理器
func successHandler() *mockHandler {
	return &mockHandler{
		executeFunc: func(ctx context.Context, payload []byte) (*TaskResult, error) {
			AppendLog(ctx, "执行成功，处理了 %d 条数据", 100)
			return &TaskResult{Message: "处理完成，共 100 条"}, nil
		},
	}
}

// failHandler intentionally unused after removing mock-only test; keep successHandler for setupTest.

const testTaskType = "test:mock_task"

func setupTest(t *testing.T) func() {
	testDB, mr, cleanup := testhelper.SetupTestEnvironment(t)
	setDBService(&mockDBService{db: testDB})
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	SetRedisClient(rdb)

	AsynqClient = asynq.NewClient(asynq.RedisClientOpt{
		Addr: mr.Addr(),
	})
	// 注册测试用 handler
	RegisterHandler(testTaskType, successHandler())
	return func() {
		if AsynqClient != nil {
			_ = AsynqClient.Close()
			AsynqClient = nil
		}
		_ = rdb.Close()
		setDBService(nil)
		SetRedisClient(nil)
		cleanup()
	}
}

func TestRegisterAndGetHandler(t *testing.T) {
	cleanup := setupTest(t)
	defer cleanup()

	// 验证 handler 已注册
	h, ok := getHandler(testTaskType)
	assert.True(t, ok, "handler should be registered")
	assert.NotNil(t, h)

	// 未注册的 handler
	_, ok = getHandler("nonexistent")
	assert.False(t, ok, "non-existent handler should return false")
}

func TestDispatchTaskRejectsNilAsynqClient(t *testing.T) {
	cleanup := setupTest(t)
	defer cleanup()

	RegisterTaskMeta(TaskMeta{Type: testTaskType, AsynqTask: testTaskType, Name: "Nil client test", Queue: QueueDefault})
	AsynqClient = nil

	_, err := DispatchTask(context.Background(), testTaskType, nil, "manual")
	require.Error(t, err)
	assert.Contains(t, err.Error(), errAsynqClientNotInitialized)
}

func TestProcessTaskUnregisteredHandlerReturnsError(t *testing.T) {
	err := ProcessTask(context.Background(), asynq.NewTask("test:unregistered_task_type", nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unregistered task handler")
}

func TestGetTaskIDFromContext(t *testing.T) {
	ctx := context.Background()

	// 空 context
	taskID := GetTaskID(ctx)
	assert.Equal(t, "", taskID)

	// 注入 taskID
	ctx = withTaskID(ctx, "test_task_123")
	taskID = GetTaskID(ctx)
	assert.Equal(t, "test_task_123", taskID)
}

func TestAppendLogWithoutTaskID(t *testing.T) {
	cleanup := setupTest(t)
	defer cleanup()
	ctx := context.Background()

	// 没有 taskID 的 context，应降级到普通日志，不报错
	AppendLog(ctx, "这条日志应该降级处理，不会报错")
}

func TestAppendLogWithTaskID(t *testing.T) {
	cleanup := setupTest(t)
	defer cleanup()
	ctx := context.Background()

	// 先创建一条执行记录
	execution := &TaskExecution{
		TaskID:      "log_test_001",
		TaskType:    testTaskType,
		TaskName:    "测试任务",
		Status:      TaskExecutionStatusRunning,
		TriggeredBy: "manual",
	}
	err := CreateTaskExecution(ctx, execution)
	require.NoError(t, err)

	// 注入 taskID 并追加日志
	ctx = withTaskID(ctx, "log_test_001")
	AppendLog(ctx, "第一条日志")
	AppendLog(ctx, "处理了 %d 条数据", 50)

	// 验证日志
	found, err := GetTaskExecutionByTaskID(ctx, "log_test_001")
	require.NoError(t, err)
	assert.Contains(t, found.Log, "第一条日志")
	assert.Contains(t, found.Log, "处理了 50 条数据")
}

func TestTaskTraceContextEnvelope(t *testing.T) {
	payload := []byte(`{"hello":"wavelet"}`)
	traceID := "4bf92f3577b34da6a3ce929d0e0e4736"
	parentCtx := otel.GetTextMapPropagator().Extract(
		context.Background(),
		propagation.MapCarrier{
			"traceparent": "00-" + traceID + "-00f067aa0ba902b7-01",
		},
	)

	wrappedPayload := injectTaskTraceContext(parentCtx, payload)
	require.NotEqual(t, string(payload), string(wrappedPayload))

	gotCtx, gotPayload, ok := extractTaskTraceContext(context.Background(), wrappedPayload)
	require.True(t, ok)
	assert.Equal(t, payload, gotPayload)
	assert.Equal(t, traceID, trace.SpanContextFromContext(gotCtx).TraceID().String())
}

func TestTaskTraceContextEnvelopeKeepsLegacyPayload(t *testing.T) {
	payload := []byte(`{"legacy":true}`)

	gotCtx, gotPayload, ok := extractTaskTraceContext(context.Background(), payload)
	require.False(t, ok)
	assert.Equal(t, context.Background(), gotCtx)
	assert.Equal(t, payload, gotPayload)
}

func TestTaskTraceContextEnvelopeSkipsEmptyContext(t *testing.T) {
	payload := []byte(`{"background":true}`)

	wrappedPayload := injectTaskTraceContext(context.Background(), payload)
	assert.Equal(t, payload, wrappedPayload)
}

func TestProcessTaskSuccess(t *testing.T) {
	cleanup := setupTest(t)
	defer cleanup()
	ctx := context.Background()

	// 注册成功 handler
	RegisterHandler(testTaskType, successHandler())

	// 创建执行记录
	execution := &TaskExecution{
		TaskID:      "process_success_001",
		TaskType:    testTaskType,
		TaskName:    "测试任务",
		Status:      TaskExecutionStatusPending,
		Retryable:   true,
		MaxRetry:    3,
		TriggeredBy: "manual",
	}
	err := CreateTaskExecution(ctx, execution)
	require.NoError(t, err)

	// 直接通过 handler 测试
	handler, ok := getHandler(testTaskType)
	require.True(t, ok)

	ctx = withTaskID(ctx, "process_success_001")
	result, err := handler.Execute(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, "处理完成，共 100 条", result.Message)

	// 验证日志被追加
	found, err := GetTaskExecutionByTaskID(ctx, "process_success_001")
	require.NoError(t, err)
	assert.Contains(t, found.Log, "执行成功，处理了 100 条数据")
}

func TestProcessTaskFailure(t *testing.T) {
	cleanup := setupTest(t)
	defer cleanup()
	ctx := context.Background()

	// 注册失败 handler
	RegisterHandler(testTaskType, failHandler())

	// 创建执行记录
	execution := &TaskExecution{
		TaskID:      "process_fail_001",
		TaskType:    testTaskType,
		TaskName:    "测试任务",
		Status:      TaskExecutionStatusPending,
		Retryable:   true,
		MaxRetry:    3,
		TriggeredBy: "manual",
	}
	err := CreateTaskExecution(ctx, execution)
	require.NoError(t, err)

	// 直接调用 handler
	handler, ok := getHandler(testTaskType)
	require.True(t, ok)

	ctx = withTaskID(ctx, "process_fail_001")
	_, err = handler.Execute(ctx, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "模拟执行失败")

	// 验证日志
	found, err := GetTaskExecutionByTaskID(ctx, "process_fail_001")
	require.NoError(t, err)
	assert.Contains(t, found.Log, "开始执行任务")
}

func TestScheduledTaskFailureOnlyLogs(t *testing.T) {
	for _, test := range []struct {
		name           string
		hideSuccessLog bool
		firstErr       error
		finalErr       error
		wantStatus     model.TaskExecutionStatus
	}{
		{name: "visible success", wantStatus: model.TaskExecutionStatusSucceeded},
		{name: "hidden success", hideSuccessLog: true},
		{name: "successful retry", hideSuccessLog: true, firstErr: errors.New("temporary failure")},
		{name: "exhausted retries", hideSuccessLog: true, firstErr: errors.New("temporary failure"), finalErr: errors.New("final failure"), wantStatus: model.TaskExecutionStatusFailed},
		{name: "permanent failure", hideSuccessLog: true, finalErr: PermanentError("invalid settings"), wantStatus: model.TaskExecutionStatusFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, redis, cleanup := testhelper.SetupTestEnvironment(t)
			t.Cleanup(cleanup)
			registerScheduleLogTestHandler(test.firstErr, test.finalErr)
			info := runScheduleLogTestTask(t, redis, test.hideSuccessLog)
			logs, total, err := repository.ListTaskExecutions(t.Context(), model.ListTaskExecutionsRequest{TaskType: testTaskType})
			require.NoError(t, err)
			if test.wantStatus == "" {
				assert.Zero(t, total)
			} else {
				require.Len(t, logs, 1)
				assert.Equal(t, info.ID, logs[0].TaskID)
				assert.Equal(t, test.wantStatus, logs[0].Status)
				assert.Equal(t, `{"scheduled":true}`, logs[0].Payload)
				assert.Contains(t, logs[0].Log, `payload: {"scheduled":true}`)
				if test.finalErr != nil {
					assert.Equal(t, test.finalErr.Error(), logs[0].ErrorMessage)
					assert.Contains(t, logs[0].Log, "Task failed")
				}
				if test.firstErr != nil {
					assert.Equal(t, 1, logs[0].RetryCount)
					assert.Contains(t, logs[0].Log, test.firstErr.Error())
				}
			}
			assert.NotContains(t, redis.Keys(), db.PrefixedKey("task:execution:log:"+info.ID))
		})
	}
}

func registerScheduleLogTestHandler(firstErr, finalErr error) {
	RegisterTaskMeta(TaskMeta{Type: testTaskType, AsynqTask: testTaskType, Name: "Scheduled log test", Queue: QueueDefault, MaxRetry: 1})
	RegisterHandler(testTaskType, &mockHandler{executeFunc: func(ctx context.Context, payload []byte) (*TaskResult, error) {
		AppendLog(ctx, "payload: %s", payload)
		if retry, _ := asynq.GetRetryCount(ctx); retry == 0 && firstErr != nil {
			return nil, firstErr
		}
		return &TaskResult{Message: "Finished"}, finalErr
	}})
}

func runScheduleLogTestTask(t *testing.T, redis *miniredis.Miniredis, hideSuccessLog bool) *asynq.TaskInfo {
	t.Helper()
	opt := asynq.RedisClientOpt{Addr: redis.Addr()}
	client := asynq.NewClient(opt)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	server := asynq.NewServer(opt, asynq.Config{
		Concurrency:              1,
		TaskCheckInterval:        10 * time.Millisecond,
		DelayedTaskCheckInterval: 10 * time.Millisecond,
		RetryDelayFunc:           func(int, error, *asynq.Task) time.Duration { return 0 },
	})
	done := make(chan struct{}, 1)
	require.NoError(t, server.Start(asynq.HandlerFunc(func(ctx context.Context, queued *asynq.Task) error {
		err := ProcessTask(ctx, queued)
		if shouldFlushTaskExecutionLog(ctx, err) {
			done <- struct{}{}
		}
		return err
	})))
	t.Cleanup(server.Shutdown)
	info, err := client.Enqueue(NewScheduledTask(testTaskType, []byte(`{"scheduled":true}`), hideSuccessLog), asynq.MaxRetry(1))
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("task did not reach completion")
	}
	return info
}

func TestCompleteTaskExecutionFlushesLog(t *testing.T) {
	cleanup := setupTest(t)
	defer cleanup()
	ctx := context.Background()

	execution := &TaskExecution{
		TaskID:      "complete_flush_001",
		TaskType:    testTaskType,
		TaskName:    "测试任务",
		Status:      TaskExecutionStatusRunning,
		TriggeredBy: "manual",
	}
	err := CreateTaskExecution(ctx, execution)
	require.NoError(t, err)

	ctx = withTaskID(ctx, execution.TaskID)
	AppendLog(ctx, "任务执行中的日志")

	finishTime := time.Now()
	completeTaskExecution(
		ctx,
		execution,
		testTaskType,
		100*time.Millisecond,
		finishTime,
		&TaskResult{Message: "处理完成"},
		nil,
		trace.SpanFromContext(ctx),
		false,
	)

	found, err := GetTaskExecutionByTaskID(ctx, execution.TaskID)
	require.NoError(t, err)
	assert.Equal(t, TaskExecutionStatusSucceeded, found.Status)
	assert.Contains(t, found.Log, "任务执行中的日志")
	assert.Contains(t, found.Log, "Task succeeded")
}

func TestPermanentErrorIsTerminalForLogFlush(t *testing.T) {
	assert.True(t, isTerminalTaskExecutionError(PermanentError("配置无效")))
	assert.False(t, isTerminalTaskExecutionError(errors.New("temporary failure")))
}

func TestRetryTask(t *testing.T) {
	cleanup := setupTest(t)
	defer cleanup()
	ctx := context.Background()

	// 创建一条失败的执行记录（可重试）
	now := time.Now()
	execution := &TaskExecution{
		TaskID:       "retry_test_001",
		TaskType:     testTaskType,
		TaskName:     "测试任务",
		Status:       TaskExecutionStatusFailed,
		Retryable:    true,
		MaxRetry:     3,
		RetryCount:   0,
		ErrorMessage: "首次执行失败",
		StartedAt:    &now,
		FinishedAt:   &now,
		Duration:     100,
		TriggeredBy:  "manual",
	}
	err := CreateTaskExecution(ctx, execution)
	require.NoError(t, err)

	// 重试
	newTaskID, err := RetryTask(ctx, execution.ID)
	require.NoError(t, err)
	assert.NotEmpty(t, newTaskID)
	assert.Contains(t, newTaskID, "retry_1_")

	// 验证新记录
	newExecution, err := GetTaskExecutionByTaskID(ctx, newTaskID)
	require.NoError(t, err)
	assert.Equal(t, TaskExecutionStatusPending, newExecution.Status)
	assert.Equal(t, 1, newExecution.RetryCount)
	assert.Equal(t, "retry", newExecution.TriggeredBy)
	assert.Equal(t, execution.TaskType, newExecution.TaskType)
	assert.True(t, newExecution.Retryable)

	// 原记录不变
	original, err := GetTaskExecutionByID(ctx, execution.ID)
	require.NoError(t, err)
	assert.Equal(t, TaskExecutionStatusFailed, original.Status)
	assert.Equal(t, 0, original.RetryCount)
}

func TestRetryTaskNotFailed(t *testing.T) {
	cleanup := setupTest(t)
	defer cleanup()
	ctx := context.Background()

	// 创建一条成功的记录
	execution := &TaskExecution{
		TaskID:      "retry_not_failed_001",
		TaskType:    testTaskType,
		TaskName:    "测试任务",
		Status:      TaskExecutionStatusSucceeded,
		Retryable:   true,
		MaxRetry:    3,
		TriggeredBy: "manual",
	}
	err := CreateTaskExecution(ctx, execution)
	require.NoError(t, err)

	// 尝试重试成功的任务
	_, err = RetryTask(ctx, execution.ID)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "只有失败的任务才能重试")
}

func TestRetryTaskNotRetryable(t *testing.T) {
	cleanup := setupTest(t)
	defer cleanup()
	ctx := context.Background()

	execution := &TaskExecution{
		TaskID:      "retry_not_allowed_001",
		TaskType:    testTaskType,
		TaskName:    "测试任务",
		Status:      TaskExecutionStatusFailed,
		Retryable:   false,
		MaxRetry:    0,
		TriggeredBy: "manual",
	}
	err := CreateTaskExecution(ctx, execution)
	require.NoError(t, err)

	_, err = RetryTask(ctx, execution.ID)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "不支持重试")
}

func TestRetryTaskNonExistent(t *testing.T) {
	cleanup := setupTest(t)
	defer cleanup()
	ctx := context.Background()

	_, err := RetryTask(ctx, 99999999)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "不存在")
}

func TestGenerateTaskID(t *testing.T) {
	id1 := generateTaskID("test_type", "manual")
	id2 := generateTaskID("test_type", "manual")

	// 两个 ID 应不同（包含 Snowflake ID）
	assert.NotEqual(t, id1, id2)
	assert.Contains(t, id1, "manual_test_type_")
}

func TestGenerateRetryTaskID(t *testing.T) {
	id := generateRetryTaskID("original_task_123", 2)
	assert.Equal(t, "retry_2_original_task_123", id)
}
