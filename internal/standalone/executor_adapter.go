// Author: xiaolicheng
package standalone

import (
	"context"

	"github.com/xiao1icheng/persona-lark/internal/executor"
)

// ExecutorAdapter exposes *Runner through the pluggable executor.Executor contract.
type ExecutorAdapter struct {
	runner *Runner
}

// NewExecutorAdapter wraps Runner as a standard executor.Executor plugin.
func NewExecutorAdapter(r *Runner) executor.Executor {
	return &ExecutorAdapter{runner: r}
}

func (a *ExecutorAdapter) Name() string { return "standalone" }

func (a *ExecutorAdapter) Capabilities() executor.Capabilities {
	return executor.Capabilities{
		SupportsReadOnlySandbox: true,
		SupportsStreaming:       true,
		SupportsMultiAccount:    true,
	}
}

func (a *ExecutorAdapter) Execute(ctx context.Context, req executor.Request, onChunk func(string)) (executor.Result, error) {
	res, err := a.runner.Run(ctx, RunRequest{
		Prompt:    req.Prompt,
		CWD:       req.CWD,
		ReadOnly:  req.ReadOnly,
		Providers: req.Providers,
		Timeout:   req.Timeout,
	}, onChunk, nil)
	return executor.Result{
		ProviderUsed: res.ProviderUsed,
		AccountUsed:  res.AccountUsed,
		FallbackUsed: res.FallbackUsed,
		Output:       res.Output,
		DurationMS:   res.DurationMS,
	}, err
}
