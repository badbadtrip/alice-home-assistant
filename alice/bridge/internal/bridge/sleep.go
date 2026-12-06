package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

type sleepState struct {
	mu    sync.Mutex
	timer *time.Timer
	until time.Time
	seq   uint64
}

func (e *Engine) handleSleepTimer(duration time.Duration, cancel, status bool) string {
	if cancel {
		if e.cancelSleepTimer() {
			return Reply("sleep_canceled", "Таймер сна отменён.")
		}
		return Reply("sleep_none", "Таймер сна не установлен.")
	}
	if status {
		until := e.SleepTimerUntil()
		if until == 0 {
			return Reply("sleep_none", "Таймер сна не установлен.")
		}
		rem := time.Until(time.Unix(until, 0)).Round(time.Minute)
		if rem < time.Minute {
			rem = time.Minute
		}
		return fmt.Sprintf("Музыка выключится примерно через %d мин.", int(rem.Minutes()))
	}
	e.setSleepTimer(duration)
	mins := int(duration.Round(time.Minute).Minutes())
	if mins < 1 {
		return fmt.Sprintf("Хорошо, выключу музыку через %d сек.", int(duration.Seconds()))
	}
	return fmt.Sprintf("Хорошо, выключу музыку через %d мин.", mins)
}

func (e *Engine) setSleepTimer(duration time.Duration) {
	e.sleep.mu.Lock()
	defer e.sleep.mu.Unlock()
	if e.sleep.timer != nil {
		e.sleep.timer.Stop()
	}
	e.sleep.seq++
	seq := e.sleep.seq
	e.sleep.until = time.Now().Add(duration)
	e.sleep.timer = time.AfterFunc(duration, func() {
		e.sleep.mu.Lock()
		if e.sleep.seq != seq {
			e.sleep.mu.Unlock()
			return
		}
		e.sleep.timer = nil
		e.sleep.until = time.Time{}
		e.sleep.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		e.pauseActivePlayer(ctx)
		slog.Info("sleep_timer_fired")
	})
}

func (e *Engine) cancelSleepTimer() bool {
	e.sleep.mu.Lock()
	defer e.sleep.mu.Unlock()
	had := e.sleep.timer != nil
	if e.sleep.timer != nil {
		e.sleep.timer.Stop()
		e.sleep.timer = nil
	}
	e.sleep.until = time.Time{}
	e.sleep.seq++
	return had
}

// SleepTimerUntil returns the Unix timestamp (seconds) when the sleep timer fires, or 0.
func (e *Engine) SleepTimerUntil() int64 {
	e.sleep.mu.Lock()
	defer e.sleep.mu.Unlock()
	if e.sleep.timer == nil || e.sleep.until.IsZero() {
		return 0
	}
	if time.Until(e.sleep.until) <= 0 {
		return 0
	}
	return e.sleep.until.Unix()
}

func (e *Engine) pauseActivePlayer(ctx context.Context) {
	if e.airPlayPlaying() {
		_ = e.AirPlay.Control(ctx, "pause")
	}
	if e.maStreaming() {
		_ = e.MusicAssistant.Control(ctx, "pause")
	}
}
