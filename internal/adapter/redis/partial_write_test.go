package redis

import (
	"context"
	"errors"
	"testing"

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
