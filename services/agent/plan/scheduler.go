package plan

import (
	"context"
	"fmt"
	"time"
)

// TaskRunner 执行单个任务。upstream 只包含已成功的直接依赖结果。
type TaskRunner func(ctx context.Context, task Task, upstream map[string]TaskResult) TaskResult

// RetryPolicy 控制任务级重试。只对 Retryable=true 的失败生效。
type RetryPolicy struct {
	MaxAttempts int
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
}

// Scheduler 执行任务图：按完成事件释放下游、有界并行、失败向依赖方传播。
//
// 设计约束:
//   - 计划修改只发生在轮次边界（RunRound 返回 NeedsReplan 后由上层串行处理），
//     调度器内部不并发修改 Plan；
//   - 收到失败/hint 后冻结就绪队列的新增，排空已就绪和在途任务后统一 replan；
//   - 幂等账本 + 任务级重试保证失败重试和 replan 重新加入时不重复执行；
//   - 已完成任务在后续轮次冻结，不会再次执行。
type Scheduler struct {
	MaxParallel int
	TaskTimeout time.Duration
	RetryPolicy RetryPolicy
	Ledger      *Ledger
	// ReplanEnabled 控制 RunRound 是否在失败/ReplanHint 时请求重规划。
	ReplanEnabled bool
}

// RoundResult 是一轮调度的结果。NeedsReplan 为 true 时，Results 是当前快照，
// 上层可以应用 diff 后带着 Results 再调用 RunRound。
type RoundResult struct {
	Results     map[string]TaskResult
	NeedsReplan bool
	Reasons     []string
}

// Run 执行整个计划（兼容旧调用）；不触发 replan。
func (s *Scheduler) Run(ctx context.Context, p *Plan, run TaskRunner) []TaskResult {
	rr := s.RunRound(ctx, p, nil, run)
	out := make([]TaskResult, 0, len(p.Tasks))
	for _, t := range p.Tasks {
		if r, ok := rr.Results[t.ID]; ok {
			out = append(out, r)
		}
	}
	return out
}

// RunRound 从 prior 结果继续执行，直到计划完成或需要 replan。
func (s *Scheduler) RunRound(ctx context.Context, p *Plan, prior map[string]TaskResult, run TaskRunner) RoundResult {
	if p == nil || len(p.Tasks) == 0 {
		return RoundResult{Results: map[string]TaskResult{}}
	}
	if run == nil {
		run = func(context.Context, Task, map[string]TaskResult) TaskResult {
			return TaskResult{Status: StatusFailed, Error: "task runner is nil"}
		}
	}
	maxParallel := s.MaxParallel
	if maxParallel <= 0 {
		maxParallel = 2
	}

	// 只有调度协程修改结果、入度和 FIFO 队列。worker 仅接收直接依赖的副本。
	results := make(map[string]TaskResult, len(p.Tasks))
	for id, r := range prior {
		results[id] = r
	}
	indeg := make(map[string]int, len(p.Tasks))
	adj := make(map[string][]Task, len(p.Tasks))
	ready := make([]Task, 0, len(p.Tasks))
	for _, t := range p.Tasks {
		if terminalStatus(prior[t.ID].Status) {
			continue
		}
		for _, dep := range t.DependsOn {
			if !terminalStatus(prior[dep].Status) {
				adj[dep] = append(adj[dep], t)
				indeg[t.ID]++
			}
		}
		if indeg[t.ID] == 0 {
			ready = append(ready, t)
		}
	}

	var reasons []string
	complete := func(r TaskResult) {
		results[r.ID] = r
		if s.ReplanEnabled {
			switch {
			case r.Status == StatusFailed:
				reasons = append(reasons, fmt.Sprintf("task %s failed: %s", r.ID, r.Error))
			case r.ReplanHint != "":
				reasons = append(reasons, fmt.Sprintf("task %s requests replan: %s", r.ID, r.ReplanHint))
			}
		}
		if len(reasons) > 0 {
			return // 未放行的下游留给下一轮，不能提前标记为终态。
		}
		for _, child := range adj[r.ID] {
			indeg[child.ID]--
			if indeg[child.ID] == 0 {
				ready = append(ready, child)
			}
		}
	}

	finished := make(chan TaskResult, min(maxParallel, len(p.Tasks)))
	running := 0
	for {
		for running < maxParallel && len(ready) > 0 && ctx.Err() == nil {
			task := ready[0]
			ready = ready[1:]
			upstream := make(map[string]TaskResult, len(task.DependsOn))
			for _, dep := range task.DependsOn {
				if results[dep].Status != StatusDone {
					upstream = nil
					break
				}
				upstream[dep] = results[dep]
			}
			if upstream == nil {
				complete(TaskResult{
					ID: task.ID, Status: StatusSkipped, Error: "依赖任务未成功完成",
					IdempotencyKey: task.IdempotencyKey,
				})
				continue
			}
			running++
			go func() {
				taskCtx := ctx
				var cancel context.CancelFunc
				if s.TaskTimeout > 0 {
					taskCtx, cancel = context.WithTimeout(ctx, s.TaskTimeout)
					defer cancel()
				}
				res := s.executeTask(taskCtx, task, upstream, run)
				res.ID = task.ID // 账本复用的是执行结果，不是原节点的 ID。
				finished <- res
			}()
		}
		if running == 0 {
			break
		}
		complete(<-finished)
		running--
	}

	if len(reasons) > 0 && ctx.Err() == nil {
		return RoundResult{Results: results, NeedsReplan: true, Reasons: reasons}
	}
	for _, task := range p.Tasks {
		if terminalStatus(results[task.ID].Status) {
			continue
		}
		st := StatusSkipped
		msg := "计划无法继续"
		if ctx.Err() != nil {
			st = StatusCanceled
			msg = ctx.Err().Error()
		}
		results[task.ID] = TaskResult{ID: task.ID, Status: st, Error: msg, IdempotencyKey: task.IdempotencyKey}
	}
	return RoundResult{Results: results}
}

func terminalStatus(st TaskStatus) bool {
	switch st {
	case StatusDone, StatusFailed, StatusSkipped, StatusCanceled:
		return true
	}
	return false
}

// executeTask 在任务级预算内执行，按 Retryable 决定是否重试。
// 同一 IdempotencyKey 通过账本去重；失败不缓存，允许下一次尝试。
func (s *Scheduler) executeTask(ctx context.Context, task Task, upstream map[string]TaskResult, run TaskRunner) TaskResult {
	maxAttempts := s.RetryPolicy.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	// 任务可以要求更少尝试（例如长任务只跑一次），但不能超过服务端上限。
	if task.MaxAttempts > 0 && task.MaxAttempts < maxAttempts {
		maxAttempts = task.MaxAttempts
	}

	var last TaskResult
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return TaskResult{
				ID: task.ID, Status: StatusCanceled, Error: ctx.Err().Error(),
				IdempotencyKey: task.IdempotencyKey, Attempts: attempt - 1,
			}
		}

		exec := func() TaskResult {
			return safeRun(run, ctx, task, upstream)
		}
		var res TaskResult
		if s.Ledger != nil {
			res, _ = s.Ledger.Do(task.IdempotencyKey, exec)
		} else {
			res = exec()
		}
		if res.ID == "" {
			res.ID = task.ID
		}
		if res.IdempotencyKey == "" {
			res.IdempotencyKey = task.IdempotencyKey
		}
		res.Attempts = attempt
		if res.Status == "" {
			if res.Error != "" {
				res.Status = StatusFailed
			} else {
				res.Status = StatusDone
			}
		}
		switch res.Status {
		case StatusDone, StatusFailed, StatusSkipped, StatusCanceled:
		default:
			res.Status = StatusFailed
			if res.Error == "" {
				res.Error = "task returned invalid status"
			}
		}
		last = res

		if res.Status != StatusFailed || !res.Retryable || attempt >= maxAttempts {
			return res
		}
		if ctx.Err() != nil {
			return res
		}

		backoff := s.backoff(attempt)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return TaskResult{
				ID: task.ID, Status: StatusCanceled, Error: ctx.Err().Error(),
				IdempotencyKey: task.IdempotencyKey, Attempts: attempt,
			}
		}
	}
	return last
}

func safeRun(run TaskRunner, ctx context.Context, task Task, upstream map[string]TaskResult) (res TaskResult) {
	defer func() {
		if r := recover(); r != nil {
			res = TaskResult{
				ID: task.ID, Status: StatusFailed,
				Error:          fmt.Sprintf("task panic: %v", r),
				IdempotencyKey: task.IdempotencyKey,
			}
		}
	}()
	return run(ctx, task, upstream)
}

func (s *Scheduler) backoff(attempt int) time.Duration {
	base := s.RetryPolicy.BaseBackoff
	if base <= 0 {
		base = 500 * time.Millisecond
	}
	maxBackoff := s.RetryPolicy.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = 5 * time.Second
	}
	d := base
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= maxBackoff {
			return maxBackoff
		}
	}
	if d > maxBackoff {
		return maxBackoff
	}
	return d
}
