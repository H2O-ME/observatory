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
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/envelope"
	"github.com/H2O-ME/observatory/agent-go/internal/state"
)

// PollInterval pending 队列的轮询间隔；命令到达到起跑的最坏延迟。
const PollInterval = 200 * time.Millisecond

// workerConcurrency 当前 pending 快照的最大并发执行数（对齐 Python worker
// ThreadPoolExecutor(max_workers=3)）。state.Store 的 Update/CompleteCommand
// 在互斥锁内完成"结果入 outbox + 移除 pending"的单次原子提交，游标只由
// ReceiveCommand/ConsumeDownlink 推进，因此并发完成各条命令不会破坏状态
// 原子性或游标顺序；同一 command_id 仍由 Dispatcher.inflight 去重。
const workerConcurrency = 3

// execConcurrency exec 子进程的最大并发数（上限 workerConcurrency-1=2）：给
// restart_agent / uninstall / files 等管理命令永远预留至少 1 个执行槽，避免
// 3 条 600s exec 占满并发池把所有管理命令饿住。
const execConcurrency = 2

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
	startedAtMS  int64

	// inflight 标记当前已派发但未完成的 EnvelopeID，配合非阻塞 Run 循环实现
	// 流式派发（长 exec 运行期间，后到的 restart_agent/uninstall 200ms 内起跑）。
	inflightMu sync.Mutex
	inflight   map[string]bool
}

// NewWorker 构建命令 worker。
func NewWorker(store *state.Store, disp *Dispatcher, wake Waker, agentVersion string) *Worker {
	return &Worker{
		store:        store,
		disp:         disp,
		wake:         wake,
		agentVersion: agentVersion,
		startedAtMS:  time.Now().UnixMilli(),
		inflight:     make(map[string]bool),
	}
}

// isNonReplayOnBootType 是“执行后进程主动退出/换包”的非幂等命令（以及语义不可安全
// 跨重启重放的 exec）：进程重启即代表它们可能已经执行过，重启后从本地 pending
// 再跑一遍会造成无限重启/自杀循环（0.3.62 mr 铁案；exec Stop-Service 同理）。
func isNonReplayOnBootType(typ string) bool {
	switch typ {
	case "restart_agent", "update", "uninstall", "reboot", "poweroff", "exec":
		return true
	}
	return false
}

// pendingCommandType 取真实命令类型：下行命令落 pending 时 pc.Type 存的是信封
// 类型（"command"），真实命令类型在 Payload 的 type 字段里——此前直接用 pc.Type
// 比对命令类型导致开机豁免全部失效（测试手工塞 pc.Type 掩盖了线上问题）。
func pendingCommandType(pc state.PendingCommand) string {
	var envelopeBody struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(pc.Payload, &envelopeBody); err == nil && envelopeBody.Type != "" {
		return envelopeBody.Type
	}
	return pc.Type
}

// Run 阻塞循环；ctx 取消即退出。启动第一轮只做清理与结算，不重放未执行过的
// 重启/换包/关机命令，且过期命令用首次接收时间判定（绝不重新起算预算）。
func (w *Worker) Run(ctx context.Context) {
	bootReplay := true
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(PollInterval):
		}
		// Run 循环非阻塞派发：本轮只负责把未在途的 pending 起成 goroutine，
		// 绝不 wg.Wait() 整批长任务，避免长 exec 饿死后续管理命令。
		w.dispatchPendingFlags(ctx, bootReplay, false)
		bootReplay = false
	}
}

// executePending 执行全部 pending；返回是否有命令被处理（单测入口）。
func (w *Worker) executePending() bool {
	return w.executePendingWithFlags(context.Background(), false)
}

// executePendingCtx 执行当前 pending 快照（最多 workerConcurrency 个并发）；
// ctx 取消时停止派发新命令并立即返回（当前未完成的命令保留 pending，下次
// 启动重放——已接受边界）。
func (w *Worker) executePendingCtx(ctx context.Context) bool {
	return w.executePendingWithFlags(ctx, false)
}

func (w *Worker) executePendingWithFlags(ctx context.Context, bootReplay bool) bool {
	return w.dispatchPendingFlags(ctx, bootReplay, true)
}

// isPriorityLifecycle 需要抢占普通队列优先起跑的生命周期/自愈命令。
func isPriorityLifecycle(typ string) bool {
	switch typ {
	case "restart_agent", "uninstall", "update", "reboot", "poweroff":
		return true
	}
	return false
}

func (w *Worker) dispatchPendingFlags(ctx context.Context, bootReplay, wait bool) bool {
	snap := w.store.Snapshot()
	if len(snap.PendingCommands) == 0 {
		return false
	}
	// 生命周期命令排在最前，其余其次，exec 最后（同等条件先救管理面）。
	pending := append([]state.PendingCommand(nil), snap.PendingCommands...)
	sort.SliceStable(pending, func(i, j int) bool {
		pi := isPriorityLifecycle(pendingCommandType(pending[i]))
		pj := isPriorityLifecycle(pendingCommandType(pending[j]))
		if pi != pj {
			return pi
		}
		ei := pendingCommandType(pending[i]) == "exec"
		ej := pendingCommandType(pending[j]) == "exec"
		return !ei && ej
	})
	var (
		handled atomic.Bool
		wg      sync.WaitGroup
		sem     = make(chan struct{}, workerConcurrency)
		execSem = make(chan struct{}, execConcurrency)
	)
	for _, pc := range pending {
		if ctx.Err() != nil {
			break
		}
		w.inflightMu.Lock()
		already := w.inflight[pc.EnvelopeID]
		if !already {
			w.inflight[pc.EnvelopeID] = true
		}
		w.inflightMu.Unlock()
		if already {
			continue
		}
		pc := pc
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				w.inflightMu.Lock()
				delete(w.inflight, pc.EnvelopeID)
				w.inflightMu.Unlock()
			}()
			isExec := pendingCommandType(pc) == "exec"
			// exec 先占 execSem（最多 2 个）再占全局 sem（3 个），保证第 3 个
			// 排队的 exec 不占用全局槽，非 exec 管理命令始终能拿到至少 1 槽。
			if isExec {
				select {
				case execSem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-execSem }()
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			if w.processPendingFlags(ctx, pc, bootReplay) {
				handled.Store(true)
			}
		}()
	}
	if wait {
		wg.Wait()
	}
	return handled.Load()
}

// processPending 处理单条 pending 命令；返回是否已产出并提交回执（ctx 取消
// 未完成返回 false，pending 保留待重放）。
func (w *Worker) processPending(ctx context.Context, pc state.PendingCommand) bool {
	return w.processPendingFlags(ctx, pc, false)
}

func (w *Worker) processPendingFlags(ctx context.Context, pc state.PendingCommand, bootReplay bool) bool {
	body, err := parsePendingBody(pc)
	if err != nil {
		log.Printf("pending %s 解析失败（%v），按 BAD_REQUEST 消化", pc.EnvelopeID, err)
		w.finishBody(pc, (&Result{OK: false, Error: err.Error(), ErrorCode: ERROR_BAD_REQUEST}).ToBody(pc.CommandID, time.Now().UnixMilli(), 0))
		return true
	}
	receivedAt := time.Now().UnixMilli()
	if pc.CreatedAtMS > 0 {
		receivedAt = pc.CreatedAtMS
	}
	if pc.DeadlineMS > 0 {
		body["deadline_ms"] = pc.DeadlineMS
	}
	cmd, err := ParseCommand(body, receivedAt)
	if err != nil {
		log.Printf("pending %s 命令解析失败（%v）", pc.EnvelopeID, err)
		w.finishBody(pc, (&Result{OK: false, Error: err.Error(), ErrorCode: ERROR_BAD_REQUEST}).ToBody(pc.CommandID, time.Now().UnixMilli(), 0))
		return true
	}
	nowMS := time.Now().UnixMilli()
	// 先判预算过期（A6 契约：已超预算回 TIMEOUT，且错误文案带排队定位信息）。
	if cmd.IsExpired(nowMS) {
		var expiredResult *Result
		if cmd.Type == "exec" {
			expiredResult = execExpiredOnArrivalResult(cmd, nowMS)
		} else {
			expiredResult = ExpiredResult(cmd)
		}
		w.finishBody(pc, expiredResult.ToBody(cmd.ID, nowMS, 0))
		return true
	}
	// 只拦截本次 Worker 启动前落盘的残留 pending；启动后新到命令即便恰逢第一轮也不跳过。
	isLeftover := bootReplay && (pc.CreatedAtMS <= 0 || pc.CreatedAtMS <= w.startedAtMS)
	if isLeftover && isNonReplayOnBootType(cmd.Type) {
		log.Printf("重启恢复：命令 %s（type=%s）属进程自退/换包/exec 非幂等类，重启后不重放", cmd.ID, cmd.Type)
		w.finishBody(pc, (&Result{
			OK: true,
			Result: map[string]any{
				"skipped_replay": true,
				"note":           "进程重启前已接收的非幂等/exec 命令，重启后不再重放；如需执行请重新下发",
			},
		}).ToBody(cmd.ID, time.Now().UnixMilli(), 0))
		return true
	}
	started := time.Now()
	result, completed := w.dispatchWithWatchdog(ctx, cmd)
	if !completed {
		return false
	}
	elapsed := time.Since(started).Milliseconds()
	w.finishBody(pc, result.ToBody(cmd.ID, time.Now().UnixMilli(), elapsed))
	return true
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
