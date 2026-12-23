package bridge

import (
	"context"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/release"
)

func (w *worker) checkUpdate() {
	if w.updateResult != nil {
		w.say(w.tr(i18n.Msg.UpdateCheckPending))
		return
	}
	accepted := w.consumeFinalAction()
	if !accepted {
		return
	}
	// The version belongs to the bridge, not to a particular OMP session.
	// The worker owns this check across session switches and cancels it on exit.
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	result := make(chan string, 1)
	w.updateResult = result
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		latest, err := release.Latest(ctx)
		if err != nil {
			result <- ""
			return
		}
		result <- latest
	}()
}

func (w *worker) finishUpdateCheck(latest string) {
	w.updateResult = nil
	if w.ctx.Err() != nil {
		return
	}
	if latest == "" {
		w.say(w.tr(i18n.Msg.UpdateCheckFailed, w.b.version))
		return
	}
	// displayVersion appends the VCS revision in parentheses, even on releases.
	current, _, _ := strings.Cut(w.b.version, " (")
	var status i18n.Message
	switch {
	case !release.IsStable(current):
		status = i18n.Msg.UpdateDevelopment
	case current == latest:
		status = i18n.Msg.UpdateCurrent
	case release.Newer(latest, current):
		status = i18n.Msg.UpdateAvailable
	default:
		status = i18n.Msg.UpdateAhead
	}
	w.say(w.tr(i18n.Msg.UpdateVersions, w.b.version, latest) + "\n" + w.tr(status))
}
