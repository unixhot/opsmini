package mesh

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestInvokePassesCallerAndPrompt(t *testing.T) {
	var gotCaller, gotPrompt string
	r := New(t.TempDir(), func(ctx context.Context, caller, prompt string) (string, error) {
		gotCaller, gotPrompt = caller, prompt
		return "ok", nil
	})
	reply, err := r.invoke(context.Background(), "mesh:peer=abc", "  检查磁盘  ")
	if err != nil || reply != "ok" {
		t.Fatalf("invoke = %q, %v", reply, err)
	}
	if gotCaller != "mesh:peer=abc" || gotPrompt != "检查磁盘" {
		t.Fatalf("caller=%q prompt=%q", gotCaller, gotPrompt)
	}
}

func TestInvokeRejectsEmptyPromptAndMissingExecutor(t *testing.T) {
	r := New(t.TempDir(), func(ctx context.Context, caller, prompt string) (string, error) { return "x", nil })
	if _, err := r.invoke(context.Background(), "mesh:x", "   "); err == nil {
		t.Fatal("empty prompt must fail")
	}
	nilExec := New(t.TempDir(), nil)
	if _, err := nilExec.invoke(context.Background(), "mesh:x", "hi"); err == nil {
		t.Fatal("nil executor must fail")
	}
}

func TestInvokeAppliesServerSideTimeout(t *testing.T) {
	old := remoteTaskTimeout
	remoteTaskTimeout = 40 * time.Millisecond
	defer func() { remoteTaskTimeout = old }()

	r := New(t.TempDir(), func(ctx context.Context, caller, prompt string) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	start := time.Now()
	_, err := r.invoke(context.Background(), "mesh:test", "long task")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "超时") {
		t.Fatalf("error should name the timeout, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout not enforced promptly: %s", elapsed)
	}
}

func TestInvokePropagatesExecutorError(t *testing.T) {
	r := New(t.TempDir(), func(ctx context.Context, caller, prompt string) (string, error) {
		return "", errors.New("AI API Key 未配置")
	})
	_, err := r.invoke(context.Background(), "mesh:test", "hi")
	if err == nil || !strings.Contains(err.Error(), "AI API Key") {
		t.Fatalf("err = %v", err)
	}
}
