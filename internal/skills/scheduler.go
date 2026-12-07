package skills

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// Scheduler delivers reminders when they are due.
type Scheduler struct {
	Store  Store
	Now    func() time.Time
	Loc    *time.Location
	Notify func(ctx context.Context, r Reminder, text string) error
	Log    *slog.Logger
	Poll   time.Duration // default 15s
	// MaxAttempts of delivery before a reminder is marked failed (default 5).
	MaxAttempts int
}

// Run checks for due reminders until ctx ends.
func (s *Scheduler) Run(ctx context.Context) {
	poll := s.Poll
	if poll <= 0 {
		poll = 15 * time.Second
	}
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(poll):
		}
	}
}

// Tick delivers every reminder that is due now.
func (s *Scheduler) Tick(ctx context.Context) {
	log := s.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now := s.Now()
	due, err := s.Store.DueReminders(ctx, now)
	if err != nil {
		log.Error("reminder.query", "error", err.Error())
		return
	}
	maxAttempts := s.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	for _, r := range due {
		text := "⏰ " + r.Text
		if now.Sub(r.Due) > 2*time.Minute { // the daemon was not running at that time
			text += fmt.Sprintf("\n(напоминание было назначено на %s)", r.Due.In(s.Loc).Format("2006-01-02 15:04"))
		}
		if err := s.Notify(ctx, r, text); err != nil {
			r.Attempts++
			status := Pending
			if r.Attempts >= maxAttempts {
				status = Failed
			}
			_ = s.Store.MarkReminder(ctx, r.ID, status, r.Attempts)
			log.Warn("reminder.notify", "reminder_id", r.ID, "attempt", r.Attempts, "status", status, "error", err.Error())
			continue
		}
		_ = s.Store.MarkReminder(ctx, r.ID, Sent, r.Attempts+1)
		log.Info("reminder.sent", "reminder_id", r.ID, "conv", r.Conv)
	}
}
