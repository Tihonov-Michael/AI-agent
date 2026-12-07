package skills

import (
	"context"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"assistant/internal/tools"
)

var moscow = func() *time.Location { l, _ := time.LoadLocation("Europe/Moscow"); return l }()

// 2026-12-07 is a Monday.
func fixedNow() time.Time { return time.Date(2026, 12, 7, 10, 0, 0, 0, moscow) }

func newPlanner() (*Planner, *tools.Registry, *MemStore) {
	st := &MemStore{}
	p := &Planner{Store: st, Loc: moscow, Now: fixedNow}
	reg := tools.NewRegistry()
	p.Register(reg)
	return p, reg, st
}

func call(reg *tools.Registry, name, args string) string {
	return reg.Execute(tools.WithConv(context.Background(), "telegram:42"), name, args)
}

func TestCurrentTime(t *testing.T) {
	_, reg, _ := newPlanner()
	out := call(reg, "current_time", `{}`)
	if !strings.Contains(out, "2026-12-07 10:00:00 Monday") || !strings.Contains(out, "+03:00") || !strings.Contains(out, "Europe/Moscow") {
		t.Fatal(out)
	}
}

func TestParseLocal(t *testing.T) {
	for in, want := range map[string]string{
		"2026-12-08 09:30":          "2026-12-08 09:30 +0300",
		"2026-12-08T09:30":          "2026-12-08 09:30 +0300",
		"2026-12-08T06:30:00Z":      "2026-12-08 09:30 +0300",
		"2026-12-08T09:30:00+03:00": "2026-12-08 09:30 +0300",
	} {
		got, dateOnly, err := ParseLocal(in, moscow)
		if err != nil || dateOnly || got.Format("2006-01-02 15:04 -0700") != want {
			t.Errorf("%q -> %v %v %v", in, got, dateOnly, err)
		}
	}
	if _, d, err := ParseLocal("2026-12-08", moscow); err != nil || !d {
		t.Fatal("a bare date must be reported as dateOnly")
	}
	if _, _, err := ParseLocal("завтра", moscow); err == nil {
		t.Fatal("free text must be rejected")
	}
}

func TestReminders(t *testing.T) {
	_, reg, st := newPlanner()
	if out := call(reg, "set_reminder", `{"text":"позвонить маме","in_minutes":90}`); !strings.Contains(out, "#1") || !strings.Contains(out, "2026-12-07 11:30") {
		t.Fatal(out)
	}
	if out := call(reg, "set_reminder", `{"text":"встреча","at":"2026-12-08 09:00"}`); !strings.Contains(out, "#2") {
		t.Fatal(out)
	}
	rs, _ := st.PendingReminders(context.Background())
	if len(rs) != 2 || rs[0].Conv != "telegram:42" || rs[0].Text != "позвонить маме" {
		t.Fatalf("%+v", rs)
	}
	for _, bad := range []string{
		`{"text":"x"}`,
		`{"text":"x","at":"2026-12-08 09:00","in_minutes":5}`,
		`{"text":"x","at":"2026-12-06 09:00"}`,
		`{"text":"x","at":"2026-12-08"}`,
		`{"text":" ","in_minutes":5}`,
		`{"text":"x","in_minutes":-5}`,
	} {
		if out := call(reg, "set_reminder", bad); !strings.Contains(strings.ToLower(out), "error") {
			t.Errorf("%s must fail, got %q", bad, out)
		}
	}
	if out := call(reg, "list_reminders", `{}`); !strings.Contains(out, "позвонить маме") || !strings.Contains(out, "встреча") {
		t.Fatal(out)
	}
	if out := call(reg, "cancel_reminder", `{"id":1}`); !strings.Contains(out, "cancelled") {
		t.Fatal(out)
	}
	if out := call(reg, "cancel_reminder", `{"id":1}`); !strings.Contains(out, "no pending") {
		t.Fatal(out)
	}
	if out := call(reg, "list_reminders", `{}`); strings.Contains(out, "позвонить") {
		t.Fatal(out)
	}
}

func TestCalendar(t *testing.T) {
	_, reg, _ := newPlanner()
	if out := call(reg, "calendar_add", `{"title":"Стоматолог","start":"2026-12-08 15:00"}`); !strings.Contains(out, "#1") || !strings.Contains(out, "15:00–16:00") || strings.Contains(out, "warning") {
		t.Fatal(out)
	}
	if out := call(reg, "calendar_add", `{"title":"Созвон","start":"2026-12-08 15:30","end":"2026-12-08 16:30"}`); !strings.Contains(out, "warning: overlaps with #1") {
		t.Fatal(out)
	}
	if out := call(reg, "calendar_add", `{"title":"Отпуск","start":"2026-12-20","end":"2026-12-22"}`); !strings.Contains(out, "all days") || !strings.Contains(out, "2026-12-20 – 2026-12-22") {
		t.Fatal(out)
	}
	if out := call(reg, "calendar_add", `{"title":"День рождения","start":"2026-12-09"}`); !strings.Contains(out, "(all day)") {
		t.Fatal(out)
	}
	if out := call(reg, "calendar_add", `{"title":"x","start":"2026-12-08 15:00","end":"2026-12-08 14:00"}`); !strings.Contains(out, "error") {
		t.Fatal(out)
	}

	out := call(reg, "calendar_list", `{}`) // today + 7 days: December 7 to 14
	if !strings.Contains(out, "Стоматолог") || !strings.Contains(out, "Созвон") || !strings.Contains(out, "День рождения") || strings.Contains(out, "Отпуск") {
		t.Fatal(out)
	}
	// A date as "to" includes that whole day.
	if out := call(reg, "calendar_list", `{"from":"2026-12-20","to":"2026-12-20"}`); !strings.Contains(out, "Отпуск") {
		t.Fatal(out)
	}
	if out := call(reg, "calendar_list", `{"from":"2026-12-25"}`); !strings.Contains(out, "no events") {
		t.Fatal(out)
	}
	if out := call(reg, "calendar_list", `{"from":"2026-12-10","to":"2026-12-09"}`); !strings.Contains(out, "error") {
		t.Fatal(out)
	}
	if out := call(reg, "calendar_delete", `{"id":1}`); !strings.Contains(out, "deleted") {
		t.Fatal(out)
	}
	if out := call(reg, "calendar_delete", `{"id":1}`); !strings.Contains(out, "no event") {
		t.Fatal(out)
	}
	if out := call(reg, "calendar_list", `{}`); strings.Contains(out, "Стоматолог") {
		t.Fatal(out)
	}
}

func TestSchedulerDelivery(t *testing.T) {
	ctx := context.Background()
	st := &MemStore{}
	now := fixedNow()
	st.AddReminder(ctx, Reminder{Conv: "c", Text: "on time", Due: now.Add(-30 * time.Second)})
	st.AddReminder(ctx, Reminder{Conv: "c", Text: "late", Due: now.Add(-3 * time.Hour)})
	st.AddReminder(ctx, Reminder{Conv: "c", Text: "future", Due: now.Add(time.Hour)})
	var got []string
	s := &Scheduler{Store: st, Now: func() time.Time { return now }, Loc: moscow,
		Notify: func(_ context.Context, r Reminder, text string) error { got = append(got, text); return nil }}
	s.Tick(ctx)
	if len(got) != 2 || got[0] != "⏰ late\n(напоминание было назначено на 2026-12-07 07:00)" || got[1] != "⏰ on time" {
		t.Fatalf("%q", got)
	}
	s.Tick(ctx)
	if len(got) != 2 {
		t.Fatal("a reminder must be delivered only once")
	}
	if rs, _ := st.PendingReminders(ctx); len(rs) != 1 || rs[0].Text != "future" {
		t.Fatalf("%+v", rs)
	}
}

func TestSchedulerRetriesThenGivesUp(t *testing.T) {
	ctx := context.Background()
	st := &MemStore{}
	now := fixedNow()
	st.AddReminder(ctx, Reminder{Conv: "c", Text: "x", Due: now})
	fail := true
	calls := 0
	notify := func(context.Context, Reminder, string) error {
		calls++
		if fail {
			return context.DeadlineExceeded
		}
		return nil
	}
	s := &Scheduler{Store: st, Now: func() time.Time { return now }, Loc: moscow, MaxAttempts: 3, Notify: notify}
	s.Tick(ctx)
	s.Tick(ctx)
	if rs, _ := st.PendingReminders(ctx); len(rs) != 1 || rs[0].Attempts != 2 {
		t.Fatalf("must stay pending after failures: %+v", rs)
	}
	fail = false
	s.Tick(ctx) // third attempt succeeds
	if rs, _ := st.PendingReminders(ctx); len(rs) != 0 || calls != 3 {
		t.Fatalf("%+v %d", rs, calls)
	}

	st2 := &MemStore{}
	st2.AddReminder(ctx, Reminder{Conv: "c", Text: "y", Due: now})
	fail = true
	s2 := &Scheduler{Store: st2, Now: func() time.Time { return now }, Loc: moscow, MaxAttempts: 2, Notify: notify}
	s2.Tick(ctx)
	s2.Tick(ctx)
	s2.Tick(ctx)
	if st2.reminders[0].Status != Failed {
		t.Fatalf("%+v", st2.reminders[0])
	}
}

// MemStore is an in-memory Store with the same rules as SQLStore, for tests.
type MemStore struct {
	mu        sync.Mutex
	reminders []Reminder
	events    []Event
}

func (m *MemStore) AddReminder(_ context.Context, r Reminder) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r.ID, r.Status = int64(len(m.reminders)+1), Pending
	m.reminders = append(m.reminders, r)
	return r.ID, nil
}
func (m *MemStore) filter(f func(Reminder) bool) []Reminder {
	var out []Reminder
	for _, r := range m.reminders {
		if f(r) {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Due.Before(out[j].Due) })
	return out
}
func (m *MemStore) PendingReminders(context.Context) ([]Reminder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.filter(func(r Reminder) bool { return r.Status == Pending }), nil
}
func (m *MemStore) DueReminders(_ context.Context, now time.Time) ([]Reminder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.filter(func(r Reminder) bool { return r.Status == Pending && !r.Due.After(now) }), nil
}
func (m *MemStore) MarkReminder(_ context.Context, id int64, status string, attempts int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reminders[id-1].Status, m.reminders[id-1].Attempts = status, attempts
	return nil
}
func (m *MemStore) CancelReminder(_ context.Context, id int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id < 1 || int(id) > len(m.reminders) || m.reminders[id-1].Status != Pending {
		return false, nil
	}
	m.reminders[id-1].Status = Cancelled
	return true, nil
}
func (m *MemStore) AddEvent(_ context.Context, e Event) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.ID = int64(len(m.events) + 1)
	m.events = append(m.events, e)
	return e.ID, nil
}
func (m *MemStore) Events(_ context.Context, from, to time.Time) ([]Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Event
	for _, e := range m.events {
		if e.ID != 0 && e.Start.Before(to) && e.End.After(from) {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out, nil
}
func (m *MemStore) DeleteEvent(_ context.Context, id int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, e := range m.events {
		if e.ID == id {
			m.events[i].ID = 0 // keep ids stable
			return true, nil
		}
	}
	return false, nil
}
