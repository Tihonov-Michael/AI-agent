package skills

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // IANA zone names must work on Windows too

	"assistant/internal/tools"
)

// Planner registers the time, reminder and personal calendar tools.
type Planner struct {
	Store Store
	Loc   *time.Location
	Now   func() time.Time
}

func (p *Planner) now() time.Time {
	if p.Now != nil {
		return p.Now().In(p.Loc)
	}
	return time.Now().In(p.Loc)
}

func (p *Planner) Register(reg *tools.Registry) {
	p.registerTime(reg)

	if p.Store == nil {
		return
	}

	p.registerReminders(reg)
	p.registerCalendar(reg)
}

func (p *Planner) registerTime(reg *tools.Registry) {
	reg.Register("current_time",
		"Returns the current local date, time and time zone. Call it before computing relative times (\"tomorrow\", \"in two hours\") for reminders and calendar events.",
		`{"type":"object","properties":{}}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			n := p.now()
			return fmt.Sprintf("%s (%s, zone %s)", n.Format("2006-01-02 15:04:05 Monday"), n.Format("-07:00"), p.Loc), nil
		})
}

func (p *Planner) registerReminders(reg *tools.Registry) {
	reg.Register("set_reminder",
		"Schedule a reminder message that will be sent to the user at the given time. Give exactly one of: at (local time \"YYYY-MM-DD HH:MM\") or in_minutes. The text is delivered as is, so write it as the message the user should read.",
		`{"type":"object","properties":{"text":{"type":"string"},"at":{"type":"string","description":"Local time, YYYY-MM-DD HH:MM"},"in_minutes":{"type":"integer","description":"Minutes from now"}},"required":["text"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct {
				Text      string
				At        string
				InMinutes int `json:"in_minutes"`
			}
			if err := json.Unmarshal(args, &a); err != nil {
				return "", err
			}
			a.Text = strings.TrimSpace(a.Text)
			if a.Text == "" {
				return "", fmt.Errorf("text is empty")
			}
			if (a.At == "") == (a.InMinutes == 0) {
				return "", fmt.Errorf("give exactly one of at and in_minutes")
			}
			var due time.Time
			if a.At != "" {
				t, dateOnly, err := ParseLocal(a.At, p.Loc)
				if err != nil {
					return "", err
				}
				if dateOnly {
					return "", fmt.Errorf("at needs a time of day: \"YYYY-MM-DD HH:MM\"")
				}
				due = t
			} else {
				if a.InMinutes < 0 {
					return "", fmt.Errorf("in_minutes must be positive")
				}
				due = p.now().Add(time.Duration(a.InMinutes) * time.Minute)
			}
			if due.Before(p.now().Add(-time.Minute)) {
				return "", fmt.Errorf("%s is in the past (now is %s)", fmtTime(due, p.Loc), fmtTime(p.now(), p.Loc))
			}
			id, err := p.Store.AddReminder(ctx, Reminder{Conv: tools.ConvFrom(ctx), Text: a.Text, Due: due})
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("reminder #%d set for %s (%s)", id, fmtTime(due, p.Loc), p.Loc), nil
		})

	reg.Register("list_reminders", "List pending reminders.",
		`{"type":"object","properties":{}}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			rs, err := p.Store.PendingReminders(ctx)
			if err != nil {
				return "", err
			}
			if len(rs) == 0 {
				return "no pending reminders", nil
			}
			var b strings.Builder
			for _, r := range rs {
				fmt.Fprintf(&b, "#%d  %s  %s\n", r.ID, fmtTime(r.Due, p.Loc), r.Text)
			}
			return b.String(), nil
		})

	reg.Register("cancel_reminder", "Cancel a pending reminder by its number.",
		`{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct{ ID int64 }
			if err := json.Unmarshal(args, &a); err != nil {
				return "", err
			}
			ok, err := p.Store.CancelReminder(ctx, a.ID)
			if err != nil {
				return "", err
			}
			if !ok {
				return fmt.Sprintf("no pending reminder #%d", a.ID), nil
			}
			return fmt.Sprintf("reminder #%d cancelled", a.ID), nil
		})
}

func (p *Planner) registerCalendar(reg *tools.Registry) {
	reg.Register("calendar_add",
		"Add an event to the user's personal calendar. start is local time \"YYYY-MM-DD HH:MM\", or just \"YYYY-MM-DD\" for an all-day event. end is optional (default: one hour after start). Reports overlaps with existing events.",
		`{"type":"object","properties":{"title":{"type":"string"},"start":{"type":"string"},"end":{"type":"string"},"notes":{"type":"string"}},"required":["title","start"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct{ Title, Start, End, Notes string }
			if err := json.Unmarshal(args, &a); err != nil {
				return "", err
			}
			a.Title = strings.TrimSpace(a.Title)
			if a.Title == "" {
				return "", fmt.Errorf("title is empty")
			}
			start, allDay, err := ParseLocal(a.Start, p.Loc)
			if err != nil {
				return "", err
			}
			var end time.Time
			switch {
			case allDay && a.End == "":
				end = start.AddDate(0, 0, 1)
			case allDay:
				last, _, err := ParseLocal(a.End, p.Loc)
				if err != nil {
					return "", err
				}
				end = last.AddDate(0, 0, 1) // the end date is the last day
			case a.End == "":
				end = start.Add(time.Hour)
			default:
				if end, _, err = ParseLocal(a.End, p.Loc); err != nil {
					return "", err
				}
			}
			if !end.After(start) {
				return "", fmt.Errorf("the end must be after the start")
			}
			clashes, err := p.Store.Events(ctx, start, end)
			if err != nil {
				return "", err
			}
			id, err := p.Store.AddEvent(ctx, Event{Title: a.Title, Start: start, End: end, AllDay: allDay, Notes: a.Notes})
			if err != nil {
				return "", err
			}
			out := fmt.Sprintf("event #%d added: %s, %s", id, fmtRange(start, end, allDay, p.Loc), a.Title)
			for _, c := range clashes {
				out += fmt.Sprintf("\nwarning: overlaps with #%d %s, %s", c.ID, fmtRange(c.Start, c.End, c.AllDay, p.Loc), c.Title)
			}
			return out, nil
		})

	reg.Register("calendar_list",
		"List events of the user's personal calendar in a period. from and to are local dates or times (default: today and the next 7 days). The period includes the whole day of to when it is a date.",
		`{"type":"object","properties":{"from":{"type":"string"},"to":{"type":"string"}}}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			from, to, err := p.period(args)
			if err != nil {
				return "", err
			}
			evs, err := p.Store.Events(ctx, from, to)
			if err != nil {
				return "", err
			}
			if len(evs) == 0 {
				return fmt.Sprintf("no events between %s and %s", fmtTime(from, p.Loc), fmtTime(to, p.Loc)), nil
			}
			var b strings.Builder
			for _, e := range evs {
				fmt.Fprintf(&b, "#%d  %s  %s", e.ID, fmtRange(e.Start, e.End, e.AllDay, p.Loc), e.Title)
				if e.Notes != "" {
					fmt.Fprintf(&b, "  (%s)", e.Notes)
				}
				b.WriteString("\n")
			}
			return b.String(), nil
		})

	reg.Register("calendar_delete", "Delete an event from the personal calendar by its number.",
		`{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a struct{ ID int64 }
			if err := json.Unmarshal(args, &a); err != nil {
				return "", err
			}
			ok, err := p.Store.DeleteEvent(ctx, a.ID)
			if err != nil {
				return "", err
			}
			if !ok {
				return fmt.Sprintf("no event #%d", a.ID), nil
			}
			return fmt.Sprintf("event #%d deleted", a.ID), nil
		})
}

// period reads optional from/to arguments. A date as "to" covers that whole day.
func (p *Planner) period(args json.RawMessage) (from, to time.Time, err error) {
	var a struct{ From, To string }
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return from, to, err
		}
	}
	n := p.now()
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, p.Loc)
	from, to = today, today.AddDate(0, 0, 8)
	if a.From != "" {
		if from, _, err = ParseLocal(a.From, p.Loc); err != nil {
			return
		}
		to = from.AddDate(0, 0, 8)
	}
	if a.To != "" {
		var dateOnly bool
		if to, dateOnly, err = ParseLocal(a.To, p.Loc); err != nil {
			return
		}
		if dateOnly {
			to = to.AddDate(0, 0, 1)
		}
	}
	if !to.After(from) {
		err = fmt.Errorf("to must be after from")
	}
	return
}

// LoadLocation returns the zone named name ("" = the computer's zone).
func LoadLocation(name string) (*time.Location, error) {
	if name == "" {
		return time.Local, nil
	}
	return time.LoadLocation(name)
}

var layouts = []string{"2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02T15:04:05"}

// ParseLocal parses "YYYY-MM-DD HH:MM" (or with T) as local time in loc, a
// bare date "YYYY-MM-DD" (dateOnly = true) or a full RFC 3339 time with offset.
func ParseLocal(s string, loc *time.Location) (t time.Time, dateOnly bool, err error) {
	s = strings.TrimSpace(s)
	for _, l := range layouts {
		if t, err := time.ParseInLocation(l, s, loc); err == nil {
			return t, false, nil
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		return t, true, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.In(loc), false, nil
	}
	return time.Time{}, false, fmt.Errorf("cannot read %q as a time: use \"YYYY-MM-DD HH:MM\" (local time) or \"YYYY-MM-DD\"", s)
}

func fmtTime(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01-02 15:04 Mon")
}

func fmtRange(start, end time.Time, allDay bool, loc *time.Location) string {
	start, end = start.In(loc), end.In(loc)
	if allDay {
		last := end.AddDate(0, 0, -1)
		if !last.After(start) {
			return start.Format("2006-01-02 Mon") + " (all day)"
		}
		return start.Format("2006-01-02") + " – " + last.Format("2006-01-02") + " (all days)"
	}
	if start.Format("2006-01-02") == end.Format("2006-01-02") {
		return start.Format("2006-01-02 Mon 15:04") + "–" + end.Format("15:04")
	}
	return start.Format("2006-01-02 Mon 15:04") + " – " + end.Format("2006-01-02 Mon 15:04")
}

// Config is everything Register needs.
type Config struct {
	Store     Store // nil: no reminders and no personal calendar
	Loc       *time.Location
	TavilyKey string
	ICSURLs   []string
}

// Register adds the skill tools that the configuration allows and returns
// short notes about what is missing, for the startup screen.
func Register(reg *tools.Registry, c Config) (enabled []string, notes []string) {
	if c.Loc == nil {
		c.Loc = time.Local
	}
	p := &Planner{Store: c.Store, Loc: c.Loc}
	p.Register(reg)
	if c.Store != nil {
		enabled = append(enabled, "reminders", "calendar")
	} else {
		notes = append(notes, "reminders and calendar are off (they need the database)")
	}
	web := &Web{TavilyKey: c.TavilyKey}
	web.Register(reg)
	enabled = append(enabled, "web_fetch")
	if c.TavilyKey != "" {
		enabled = append(enabled, "web_search")
	} else {
		notes = append(notes, "web_search is off (set TAVILY_API_KEY)")
	}
	var urls []string
	for _, u := range c.ICSURLs {
		if u = strings.TrimSpace(u); u != "" {
			urls = append(urls, u)
		}
	}
	if len(urls) > 0 {
		(&ExternalCalendars{URLs: urls, Loc: c.Loc}).Register(reg, p)
		enabled = append(enabled, "external_calendar")
	} else {
		notes = append(notes, "external calendar is off (set ASSISTANT_ICS_URLS)")
	}
	return enabled, notes
}
