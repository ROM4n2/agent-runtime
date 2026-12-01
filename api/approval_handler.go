package api

// 本文件实现人工审批端点 POST /tasks/{id}/approve（ADR-0027 决策 6）。
//
// 分层约束：api 只依赖 store 与消费者接口 TaskRunner，绝不 import worker。
// 断点能力通过类型断言 store.CheckpointStore 获取，与 SessionStore 同一手法。

import (
	"agent-runtime/agent"
	"agent-runtime/metrics"
	"agent-runtime/store"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
)

// maxApprovalReasonLen 限制审批理由长度：理由会进断点与模型上下文，
// 超长文案会把上游 prompt 撑爆，也可能被用来投递注入内容。
const maxApprovalReasonLen = 256

// approvalRequest 是审批请求体。字段名与 agent.ApprovalDecision 保持一致：
// 两个结构体描述同一份契约，字段漂移会让「批了却没生效」变成静默故障。
type approvalRequest struct {
	CallID        string `json:"call_id"`
	Approved      bool   `json:"approved"`
	Reason        string `json:"reason,omitempty"`
	AbortOnReject bool   `json:"abort_on_reject,omitempty"`
}

// checkpointStore 取出断点存储能力；存储后端不支持时 ok=false，端点回 501。
func (h *Handler) checkpointStore() (store.CheckpointStore, bool) {
	cps, ok := h.store.(store.CheckpointStore)
	return cps, ok
}

// HandleApprove 处理人工审批批复：CAS 消费决议 → 任务切回 pending → 唤醒 worker。
//
// 响应契约：202 已受理（任务已回到 pending）、400 缺 call_id 或 JSON 非法、
// 404 任务不存在、409 任务不在 waiting_approval 或 call_id 不匹配。
func (h *Handler) HandleApprove(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cps, ok := h.checkpointStore()
	if !ok {
		// 内存桩等实现不支持断点：显式 501 而不是假装受理，
		// 否则客户端会以为批复成功、实际上没人能唤醒任务。
		http.Error(w, "approval is not supported by the configured store", http.StatusNotImplemented)
		return
	}

	var req approvalRequest
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if req.CallID == "" {
		http.Error(w, "call_id is required", http.StatusBadRequest)
		return
	}

	rawDecision, err := json.Marshal(agent.ApprovalDecision{
		CallID:        req.CallID,
		Approved:      req.Approved,
		Reason:        sanitizeText(req.Reason, maxApprovalReasonLen),
		AbortOnReject: req.AbortOnReject,
	})
	if err != nil {
		// 结构体全为可编码字段，此分支不可达；仍显式处理以免静默写出空决议。
		slog.Error("approve: marshal decision failed", "task_id", id, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if err := cps.ResolveApproval(r.Context(), id, req.CallID, string(rawDecision)); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			http.Error(w, "task not found", http.StatusNotFound)
		case errors.Is(err, store.ErrConflict):
			// 并发重复提交、call_id 不匹配、任务已不在挂起态，全部收敛为 409，
			// 不给客户端区分「为什么被拒」的余量，避免探测器枚举内部状态。
			http.Error(w, "task is not waiting for this approval", http.StatusConflict)
		default:
			slog.Error("approve: resolve failed", "task_id", id, "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		return
	}
	metrics.IncApprovalDecision(approvalDecisionLabel(req.Approved))

	// 决议成功后必须显式唤醒：审批是外部事件驱动的重新调度，
	// 不 Enqueue 任务会一直 pending 到下一次有人提交任务才被顺手抢占。
	if err := h.runner.Enqueue(id); err != nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "service unavailable: task queue is full", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	if err := json.NewEncoder(w).Encode(map[string]string{"id": id, "status": store.StatusPending}); err != nil {
		slog.Error("encode response", "error", err)
	}
}

// approvalDecisionLabel 把布尔决议映射成指标标签。
func approvalDecisionLabel(approved bool) string {
	if approved {
		return "approve"
	}
	return "reject"
}
