package i18n

var Pause = struct {
	Command, Help, Paused, Duration, PauseButton, ContinueButton Message
	On, Off, Disconnected, Rejected, Unconfirmed                 Message
}{
	Command:        message("Pause or continue agents in this OMP process", "暂停或继续当前 OMP 进程的所有 Agent"),
	Help:           message("Toggle with /pause, or use /pause on and /pause off. Running calls finish. The process stays open while paused. Restarting ends the pause; use /goal resume for a saved goal.", "用 /pause 切换, 或用 /pause on 暂停, /pause off 继续. 已开始的调用会完成. 暂停期间保留进程. 重启后暂停失效, 已保存的目标可用 /goal resume 继续."),
	Paused:         message("Paused", "已暂停"),
	Duration:       message("Agents paused for %s", "Agent 已暂停 %s"),
	PauseButton:    message("Pause", "暂停"),
	ContinueButton: message("Continue", "继续"),
	On:             message("Agents paused. Running calls can finish. Use /pause off to continue.", "Agent 已暂停. 已开始的调用仍可完成. 用 /pause off 继续."),
	Off:            message("Agent pause is off.", "已解除 Agent 暂停."),
	Disconnected:   message("No connected OMP process. A pause does not survive a restart.", "当前没有连接的 OMP 进程. 暂停状态不会跨重启保留."),
	Rejected:       message("OMP rejected the pause control. Requires OMP 19.9.2 or later.", "OMP 拒绝了暂停控制. 需要 OMP 19.9.2 或更高版本."),
	Unconfirmed:    message("Could not confirm the pause state. Use /pause off to allow work to continue.", "无法确认暂停状态. 可用 /pause off 允许任务继续执行."),
}
