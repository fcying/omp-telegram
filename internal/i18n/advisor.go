package i18n

var Advisor = struct {
	Status, Progress Message
}{
	Status:   message(" | %s reviewing", " | 审查中 %s"),
	Progress: message("**Advisors reviewing:** %d", "**审查中的顾问:** %d"),
}
