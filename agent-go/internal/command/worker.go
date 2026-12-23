// 命令 worker：消费 agent-state.json 里的 pending_commands（COMPATIBILITY §7）。
// 流程：取 pending → 预算检查（A6）→ 分发执行 → 结果入 outbox + 移除 pending
// （同一提交）→ 唤醒链路发送。重启恢复：pending 重执行（重复执行 = 已接受
// 边界，服务端按 command_id 幂等）、outbox 补发（结果不静默丢失）。
package command

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/envelope"
	"github.com/H2O-ME/observatory/agent-go/internal/state"
)

// PollInterval pending 队列的轮询间隔；命令到达到起跑的最坏延迟。
const PollInterval = 200 * time.Millisecond

// handlerWatchdog 单条命令处理器的最长等待（Python 0.3.21
// COMMAND_HANDLER_WATCHDOG_S=660s 同语义）：处理器挂死（例如网络盘 IO 卡死）
// 绝不能冻结 worker 导致所有后续命令永远不执行。到点放弃等待回 TIMEOUT，
// 卡住的 goroutine 随进程生命周期结束（后续命令继续处理）。
var handlerWatchdog = 660 * time.Second

// Waker 结果落盘后唤醒链路（由 Link 注入：立即 flush outbox）。
type Waker func()

// Worker pending 命令消费循环。
type Worker struct {
	store        *state.Store
	disp         *Dispatcher
	wake         Waker
	agentVersion string
}

// NewWorker 构建命令 worker。
func NewWorker(store *state.Store, disp *Dispatcher, wake Waker, agentVersion string) *Worker {
	return &Worker{store: store, disp: disp, wake: wake, agentVersion: agentVersion}
}

// Run 阻塞循环；ctx 取消即退出。
func (w *Worker) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(PollInterval):
		}
		if !w.executePendingCtx(ctx) {
			continue
		}
	}
}

// executePending 执行全部 pending；返回是否有命令被处理（单测入口）。
func (w *Worker) executePending() bool {
	return w.executePendingCtx(context.Background())
}

// executePendingCtx 执行全部 pending；ctx 取消时停止派发新命令并立即返回
// （当前未完成的命令保留 pending，下次启动重放——已接受边界）。
func (w *Worker) executePendingCtx(ctx context.Context) bool {
	snap := w.store.Snapshot()
	if len(snap.PendingCommands) == 0 {
		return false
	}
	handled := false
	for _, pc := range snap.PendingCommands {
		if ctx.Err() != nil {
			return handled
		}
		body, err := parsePendingBody(pc)
		if err != nil {
			log.Printf("pending %s 解析失败（%v），按 BAD_REQUEST 消化", pc.EnvelopeID, err)
			w.finishBody(pc, (&Result{OK: false, Error: err.Error(), ErrorCode: ERROR_BAD_REQUEST}).ToBody(pc.CommandID, time.Now().UnixMilli(), 0))
			handled = true
			continue
		}
		cmd, err := ParseCommand(body, time.Now().UnixMilli())
		if err != nil {
			log.Printf("pending %s 命令解析失败（%v）", pc.EnvelopeID, err)
			w.finishBody(pc, (&Result{OK: false, Error: err.Error(), ErrorCode: ERROR_BAD_REQUEST}).ToBody(pc.CommandID, time.Now().UnixMilli(), 0))
			handled = true
			continue
		}
		// A6：执行前预算检查——已超预算直接 TIMEOUT 回执，绝不执行动作。
		var result *Result
		var elapsed int64
		if cmd.IsExpired(time.Now().UnixMilli()) {
			result = ExpiredResult(cmd)
		} else {
			started := time.Now()
			var completed bool
			result, completed = w.dispatchWithWatchdog(ctx, cmd)
			if !completed {
				return handled
			}
			elapsed = time.Since(started).Milliseconds()
		}
		w.finishBody(pc, result.ToBody(cmd.ID, time.Now().UnixMilli(), elapsed))
		handled = true
	}
	return handled
}

// dispatchWithWatchdog 在独立 goroutine 执行处理器并限时等待；超时回
// TIMEOUT 并继续处理后续命令（不阻塞 worker 循环）。completed=false 表示
// ctx 被取消（停服），调用方不得提交回执、pending 保留待下次启动重放。
func (w *Worker) dispatchWithWatchdog(ctx context.Context, cmd *Command) (result *Result, completed bool) {
	timeout := handlerWatchdog
	if cmd.DeadlineMS > 0 {
		if budget := time.Duration(cmd.DeadlineMS)*time.Millisecond + 30*time.Second; budget > timeout {
			timeout = budget
		}
	}
	if timeout <= 0 {
		return w.disp.Dispatch(cmd), true
	}
	done := make(chan *Result, 1)
	go func() { done <- w.disp.Dispatch(cmd) }()
	select {
	case result := <-done:
		return result, true
	case <-ctx.Done():
		// 优先取回已完成的处理器结果，避免无谓的重放。
		select {
		case result := <-done:
			return result, true
		default:
		}
		log.Printf("停服取消：命令 %s（type=%s）未完成，保留 pending 待下次启动重放", cmd.ID, cmd.Type)
		return nil, false
	case <-time.After(timeout):
		log.Printf("命令 %s（type=%s）处理器超过 %.0fs 未返回，放弃等待（worker 继续）",
			cmd.ID, cmd.Type, timeout.Seconds())
		abandoned := &Result{
			OK:        false,
			Error:     fmt.Sprintf("命令处理器超过 %.0fs 未返回，已放弃等待，worker 继续处理后续命令", timeout.Seconds()),
			ErrorCode: ERROR_TIMEOUT,
		}
		// 清 inflight 并缓存超时回执：同一 command_id 重投拿到 TIMEOUT 而不是
		// IN_FLIGHT，且不会再启动第二个处理器并发执行同一命令。
		return w.disp.Abandon(cmd.ID, abandoned), true
	}
}

// finishBody 结果入 outbox + 移除 pending（同一提交），然后唤醒链路。
func (w *Worker) finishBody(pc state.PendingCommand, body map[string]any) {
	env := envelope.NewEnvelope("result", body, time.Now().UnixMilli(), "")
	if err := w.store.CompleteCommand(pc.EnvelopeID, env); err != nil {
		log.Printf("结果落盘失败（envelope %s，pending 保留待重试）: %v", pc.EnvelopeID, err)
		return
	}
	if w.wake != nil {
		w.wake()
	}
}

// parsePendingBody pending 的 Payload 字段（信封 body 的 JSON）还原为 map。
func parsePendingBody(pc state.PendingCommand) (map[string]any, error) {
	var body map[string]any
	if err := json.Unmarshal(pc.Payload, &body); err != nil {
		return nil, err
	}
	return body, nil
}
