package i18n

var Tan = struct {
	Command, Help, Unavailable, Ambiguous, Awaiting, Running, Completed, Failed, Stopped, Uncertain, StopFailed, Tools Message
}{
	Command:     message("Run work in a background agent", "在后台代理中执行任务"),
	Help:        message("Start a background agent in this session's working tree, even during a turn. Its Stop button affects only that agent. Native tool policies apply without approval prompts.", "在当前会话的工作树中启动后台代理, 主任务运行时也可使用. 进度上的停止按钮只停止该代理. 遵循原生工具策略, 不弹出审批请求."),
	Unavailable: message("The native /tan command or subagent progress is unavailable in this session.", "当前会话不支持原生 /tan 命令或子代理进度."),
	Ambiguous:   message("An identical /tan request is still starting. Wait for it to start or change the work description.", "相同的 /tan 任务正在启动. 请等待启动完成或更改任务描述."),
	Awaiting:    message("Waiting for agent ID", "等待分配 Agent ID"),
	Running:     message("Running", "运行中"),
	Completed:   message("Completed", "已完成"),
	Failed:      message("Failed", "失败"),
	Stopped:     message("Stopped", "已停止"),
	Uncertain:   message("Outcome unknown. The task will not be replayed.", "结果不确定, 不会自动重试."),
	StopFailed:  message("Stop not confirmed. Waiting for the native result.", "无法确认停止, 等待原生结果."),
	Tools:       message("Tools: %d", "工具调用: %d"),
}
