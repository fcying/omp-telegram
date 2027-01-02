package i18n

var Advisor = struct {
	Status, Progress Message
}{
	Status:   message("Advisors reviewing: %s", "审查中的顾问: %s"),
	Progress: message("**Advisors reviewing:** %d", "**审查中的顾问:** %d"),
}
