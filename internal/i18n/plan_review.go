package i18n

var PlanReview = struct {
	Busy, Unavailable, ExecutionFailed, Unconfirmed Message
}{
	Busy:            message("Wait for the current task or review to finish, or stop it before using /plan_review.", "请等待当前任务或审阅结束, 或先停止它, 再使用 /plan_review."),
	Unavailable:     message("The current OMP session does not offer the /plan-review builtin. No command was sent.", "当前 OMP 会话不提供 /plan-review 内置命令. 未发送命令."),
	ExecutionFailed: message("OMP could not start the approved plan. Your next prompt may include it. Check the session before continuing.", "OMP 无法启动已批准的计划. 下一条提示可能会包含该计划. 请先检查会话再继续."),
	Unconfirmed:     message("Plan review is still unconfirmed. Queued messages will wait. Use /stop to cancel the review, background tasks and queued messages.", "计划审批状态仍未确认, 排队消息将继续等待. 可用 /stop 取消审批, 后台任务和排队消息."),
}
