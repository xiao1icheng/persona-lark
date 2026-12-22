// Author: xiaolicheng
package standalone

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/codexpool"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
)

func TestStandaloneRunnerCodexPoolRotationAndProviderFailover(t *testing.T) {
	fakeHome := t.TempDir()
	studioHome := filepath.Join(fakeHome, ".studio")
	for _, d := range []string{".codex", ".codex-second"} {
		dir := filepath.Join(fakeHome, d)
		_ = os.MkdirAll(dir, 0o700)
		_ = os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{}`), 0o600)
	}

	var calls []string
	var streamed []string
	runner := &Runner{
		StudioHome: studioHome,
		UserHome:   fakeHome,
		PoolCfg:    config.CodexPoolConfig{AutoDiscover: true},
		ExecFn: func(_ context.Context, prov, codexHome string, _ RunRequest, onChunk func(string)) (string, error) {
			tag := prov
			if codexHome != "" {
				tag += ":" + filepath.Base(codexHome)
			}
			calls = append(calls, tag)
			if strings.HasSuffix(codexHome, ".codex") {
				return "", errors.New("HTTP 429 rate limit exceeded")
			}
			if onChunk != nil {
				onChunk("第一段进展")
			}
			return "备号顺利完成任务分析", nil
		},
	}

	res, err := runner.Run(context.Background(), RunRequest{
		Prompt:    "检查一下订单接口状态",
		ReadOnly:  true,
		Providers: []string{"codex", "agy"},
	}, func(s string) { streamed = append(streamed, s) }, nil)
	if err != nil {
		t.Fatalf("expected second codex account to succeed, got err=%v", err)
	}
	if res.ProviderUsed != "codex" || res.AccountUsed != "codex-second" || !res.FallbackUsed {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(calls) != 2 || calls[0] != "codex:.codex" || calls[1] != "codex:.codex-second" {
		t.Fatalf("expected primary->second rotation, got calls=%v", calls)
	}
	if len(streamed) != 1 || streamed[0] != "第一段进展" {
		t.Fatalf("expected streaming chunk forwarded, got %v", streamed)
	}

	// Verify primary account is now cooled down in shared codexpool!
	pool := codexpool.OpenWithUserHome(studioHome, fakeHome, config.CodexPoolConfig{AutoDiscover: true})
	snap := pool.Snapshot(time.Now().UTC())
	if snap.Healthy != 1 || snap.Cooling != 1 {
		t.Fatalf("expected 1 healthy + 1 cooling after 429, got %+v", snap)
	}

	// Now fail secondary too -> MUST seamlessly fall over to agy!
	runner.ExecFn = func(_ context.Context, prov, _ string, _ RunRequest, _ func(string)) (string, error) {
		if prov == "codex" {
			return "", errors.New("503 service unavailable")
		}
		return "AGY 独立兜底成功", nil
	}
	res2, err := runner.Run(context.Background(), RunRequest{
		Prompt:    "继续排查",
		ReadOnly:  true,
		Providers: []string{"codex", "agy"},
	}, nil, nil)
	if err != nil || res2.ProviderUsed != "agy" || !res2.FallbackUsed {
		t.Fatalf("expected fallback to agy, got res=%+v err=%v", res2, err)
	}
}

func TestHasWriteIntent(t *testing.T) {
	for _, ro := range []string{
		"帮我查一下今天的订单汇总和报错原因",
		"给我看下A2A这个群的群聊信息",
		"列出当前有哪些服务状态",
	} {
		if HasWriteIntent(ro) {
			t.Fatalf("read-only query %q misclassified as write intent", ro)
		}
	}
	for _, wr := range []string{
		"帮我修改支付回调逻辑并提交分支",
		"帮我跑一下脚本清理临时表",
		"重启一下测试服务",
		"给这个群发消息通知大家",
		"帮我解锁这张卡",
		"帮我建单记录这个问题",
	} {
		if !HasWriteIntent(wr) {
			t.Fatalf("write/side-effect request %q not detected", wr)
		}
	}
}
