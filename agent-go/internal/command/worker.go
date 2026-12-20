// 命令 worker：消费 agent-state.json 里的 pending_commands（COMPATIBILITY §7）。
// 流程：取 pending → 预算检查（A6）→ 分发执行 → 结果入 outbox + 移除 pending
// （同一提交）→ 唤醒链路发送。重启恢复：pending 重执行（重复执行 = 已接受
// 边界，服务端按 command_id 幂等）、outbox 补发（结果不静默丢失）。
package command

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/envelope"
	"github.com/H2O-ME/observatory/agent-go/internal/state"
)

// PollInterval pending 队列的轮询间隔；命令到达到起跑的最坏延迟。
const PollInterval = 200 * time.Millisecond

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
		if !w.executePending() {
			continue
		}
	}
}

// executePending 执行全部 pending；返回是否有命令被处理。
func (w *Worker) executePending() bool {
	snap := w.store.Snapshot()
	if len(snap.PendingCommands) == 0 {
		return false
	}
	handled := false
	for _, pc := range snap.PendingCommands {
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
			result = w.disp.Dispatch(cmd)
			elapsed = time.Since(started).Milliseconds()
		}
		w.finishBody(pc, result.ToBody(cmd.ID, time.Now().UnixMilli(), elapsed))
		handled = true
	}
	return handled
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
