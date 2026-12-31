package redis

import (
	"context"
	"errors"
	"testing"

	types "dbbridge/pkg"

	"github.com/redis/go-redis/v9"
)

func TestRedisPipelinePartialWriteErrorCountsConfirmedAndUncertainRows(t *testing.T) {
	failed := redis.NewCmd(context.Background(), "SET", "bad", "value")
	failed.SetErr(errors.New("connection reset"))
	commands := []redis.Cmder{
		redis.NewCmd(context.Background(), "SET", "ok", "value"),
		failed,
		redis.NewCmd(context.Background(), "SET", "also-ok", "value"),
	}
	got := redisPipelinePartialWriteError(commands, []int{11, 12, 13}, errors.New("pipeline failed"), 7, 20)
	if got == nil {
		t.Fatal("expected partial write error")
	}
	if got.CommittedRows != 9 {
		t.Fatalf("CommittedRows = %d, want 9", got.CommittedRows)
	}
	if got.UncertainRows != 1 {
		t.Fatalf("UncertainRows = %d, want 1", got.UncertainRows)
	}
	if got.NotAttemptedRows != 10 {
		t.Fatalf("NotAttemptedRows = %d, want 10", got.NotAttemptedRows)
	}
	if got.TotalRows != 20 {
		t.Fatalf("TotalRows = %d, want 20", got.TotalRows)
	}
	if !errors.Is(got, failed.Err()) {
		t.Fatal("partial write error should unwrap command failure")
	}
}

func TestRedisPipelinePartialWriteErrorReturnsNilOnSuccess(t *testing.T) {
	commands := []redis.Cmder{
		redis.NewCmd(context.Background(), "SET", "one", "1"),
		redis.NewCmd(context.Background(), "SET", "two", "2"),
	}
	if got := redisPipelinePartialWriteError(commands, []int{1, 2}, nil, 0, 2); got != nil {
		t.Fatalf("expected nil, got %v", got)
	}
}

func TestRedisStoppedWriteErrorPreservesCommittedRows(t *testing.T) {
	cause := errors.New("invalid row after first pipeline")
	got := redisStoppedWriteError(cause, 10, 25)
	var partial *types.PartialWriteError
	if !errors.As(got, &partial) {
		t.Fatalf("expected PartialWriteError, got %T: %v", got, got)
	}
	if partial.CommittedRows != 10 || partial.UncertainRows != 0 ||
		partial.NotAttemptedRows != 15 || partial.TotalRows != 25 {
		t.Fatalf("unexpected partial counts: %+v", partial)
	}
	if !errors.Is(got, cause) {
		t.Fatal("partial error should preserve the original cause")
	}
}

func TestRedisStoppedWriteErrorLeavesZeroCommitErrorUnchanged(t *testing.T) {
	cause := errors.New("invalid first row")
	if got := redisStoppedWriteError(cause, 0, 25); got != cause {
		t.Fatalf("error with no committed rows should remain unchanged, got %v", got)
	}
}

func TestRedisStoppedWriteErrorDoesNotDoubleWrapPartialWrite(t *testing.T) {
	partial := &types.PartialWriteError{
		CommittedRows:    3,
		UncertainRows:    1,
		NotAttemptedRows: 6,
		TotalRows:        10,
		Err:              errors.New("pipeline failed"),
	}
	if got := redisStoppedWriteError(partial, 3, 10); got != partial {
		t.Fatalf("existing partial error should be preserved, got %v", got)
	}
}

func TestRedisPipelinePartialWriteErrorMarksTransportFailureAsUncertain(t *testing.T) {
	transportErr := errors.New("read: connection reset")
	commands := []redis.Cmder{
		redis.NewCmd(context.Background(), "SET", "one", "1"),
		redis.NewCmd(context.Background(), "SET", "two", "2"),
	}
	for _, command := range commands {
		command.SetErr(transportErr)
	}

	got := redisPipelinePartialWriteError(commands, []int{21, 22}, transportErr, 5, 12)
	if got == nil {
		t.Fatal("expected partial write error")
	}
	if got.CommittedRows != 5 || got.UncertainRows != 2 ||
		got.NotAttemptedRows != 5 || got.TotalRows != 12 {
		t.Fatalf("unexpected transport-failure counts: %+v", got)
	}
	if !errors.Is(got, transportErr) {
		t.Fatal("partial write error should preserve the transport failure")
	}
}
