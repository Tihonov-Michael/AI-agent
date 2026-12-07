package skills

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"assistant/internal/tools"
)

func ics(events ...string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" + strings.Join(events, "") + "END:VCALENDAR\r\n"
}

func vevent(lines ...string) string {
	return "BEGIN:VEVENT\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\n"
}

func day(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, moscow)
}

func starts(occ []Occurrence) []string {
	var out []string
	for _, o := range occ {
		out = append(out, o.Start.In(moscow).Format("01-02 15:04")+" "+o.Summary)
	}
	return out
}

func expand(t *testing.T, data string, from, to time.Time) []Occurrence {
	t.Helper()
	evs, warns := ParseICS(data, moscow)
	if len(warns) > 0 {
		t.Logf("parse warnings: %v", warns)
	}
	occ, _ := Expand(evs, from, to)
	return occ
}

func TestParseICSBasics(t *testing.T) {
	data := ics(
		vevent("UID:1", "SUMMARY:Meeting\\, with team", "DTSTART;TZID=Europe/Berlin:20261210T100000", "DTEND;TZID=Europe/Berlin:20261210T110000",
			"LOCATION:Room 1", "DESCRIPTION:Line one\\nLine two and a very long text that is folded across",
			"  two lines"),
		vevent("UID:2", "SUMMARY:UTC call", "DTSTART:20261211T090000Z", "DTEND:20261211T100000Z"),
		vevent("UID:3", "SUMMARY:Holiday", "DTSTART;VALUE=DATE:20261212", "DTEND;VALUE=DATE:20261214"),
		vevent("UID:4", "SUMMARY:Floating", "DTSTART:20261213T180000"),
		vevent("UID:5", "SUMMARY:Dropped", "STATUS:CANCELLED", "DTSTART:20261213T180000Z"),
	)
	evs, warns := ParseICS(data, moscow)
	if len(warns) != 0 || len(evs) != 5 {
		t.Fatalf("%v %d", warns, len(evs))
	}
	if evs[0].Summary != "Meeting, with team" || evs[0].Start.UTC().Hour() != 9 || evs[0].Location != "Room 1" {
		t.Fatalf("%+v", evs[0])
	}
	if !strings.Contains(evs[0].Description, "Line one\nLine two and a very long text that is folded across two lines") {
		t.Fatalf("unfolding failed: %q", evs[0].Description)
	}
	if evs[1].Start.In(moscow).Hour() != 12 {
		t.Fatalf("UTC time: %v", evs[1].Start.In(moscow))
	}
	if !evs[2].AllDay || evs[2].End.Sub(evs[2].Start) != 48*time.Hour {
		t.Fatalf("all day: %+v", evs[2])
	}
	if evs[3].Start.In(moscow).Hour() != 18 {
		t.Fatalf("floating time uses the default zone: %v", evs[3].Start)
	}
	occ, _ := Expand(evs, day(2026, 12, 1, 0, 0), day(2026, 12, 31, 0, 0))
	if len(occ) != 4 {
		t.Fatalf("the cancelled event must be skipped: %v", starts(occ))
	}
	if got := expand(t, data, day(2026, 12, 12, 0, 0), day(2026, 12, 13, 0, 0)); len(got) != 1 || got[0].Summary != "Holiday" {
		t.Fatalf("overlap filter: %v", starts(got))
	}
}

func TestUnknownZoneIsReported(t *testing.T) {
	_, warns := ParseICS(ics(vevent("UID:1", "SUMMARY:x", "DTSTART;TZID=Russia TZ 2 Standard Time:20261210T100000")), moscow)
	if len(warns) != 1 || !strings.Contains(warns[0], "Russia TZ 2") {
		t.Fatalf("%v", warns)
	}
}

func TestRecurrence(t *testing.T) {
	from, to := day(2026, 12, 1, 0, 0), day(2027, 1, 1, 0, 0)
	cases := []struct {
		name  string
		lines []string
		want  string
	}{
		{"daily interval", []string{"DTSTART;TZID=Europe/Moscow:20261201T090000", "RRULE:FREQ=DAILY;INTERVAL=10"},
			"12-01 09:00 e|12-11 09:00 e|12-21 09:00 e|12-31 09:00 e"},
		{"weekly byday", []string{"DTSTART;TZID=Europe/Moscow:20261201T090000", "RRULE:FREQ=WEEKLY;BYDAY=TU,TH;UNTIL=20261217T235959Z"},
			"12-01 09:00 e|12-03 09:00 e|12-08 09:00 e|12-10 09:00 e|12-15 09:00 e|12-17 09:00 e"},
		{"count", []string{"DTSTART;TZID=Europe/Moscow:20261203T090000", "RRULE:FREQ=WEEKLY;COUNT=3"},
			"12-03 09:00 e|12-10 09:00 e|12-17 09:00 e"},
		{"biweekly", []string{"DTSTART;TZID=Europe/Moscow:20261201T090000", "RRULE:FREQ=WEEKLY;INTERVAL=2"},
			"12-01 09:00 e|12-15 09:00 e|12-29 09:00 e"},
		{"monthly second tuesday", []string{"DTSTART;TZID=Europe/Moscow:20261208T090000", "RRULE:FREQ=MONTHLY;BYDAY=2TU;COUNT=2"},
			"12-08 09:00 e"},
		{"monthly last friday", []string{"DTSTART;TZID=Europe/Moscow:20261225T090000", "RRULE:FREQ=MONTHLY;BYDAY=-1FR;COUNT=2"},
			"12-25 09:00 e"},
		{"monthly day 31 skips short months", []string{"DTSTART;TZID=Europe/Moscow:20261031T090000", "RRULE:FREQ=MONTHLY;COUNT=3"},
			"12-31 09:00 e"},
		{"exdate", []string{"DTSTART;TZID=Europe/Moscow:20261201T090000", "RRULE:FREQ=DAILY;COUNT=3", "EXDATE;TZID=Europe/Moscow:20261202T090000"},
			"12-01 09:00 e|12-03 09:00 e"},
		{"yearly", []string{"DTSTART;TZID=Europe/Moscow:20161215T090000", "RRULE:FREQ=YEARLY"},
			"12-15 09:00 e"},
	}
	for _, c := range cases {
		data := ics(vevent(append([]string{"UID:u", "SUMMARY:e"}, c.lines...)...))
		got := strings.Join(starts(expand(t, data, from, to)), "|")
		if got != c.want {
			t.Errorf("%s:\n got  %s\n want %s", c.name, got, c.want)
		}
	}
}

func TestRecurrenceOverrideAndUnsupported(t *testing.T) {
	from, to := day(2026, 12, 1, 0, 0), day(2026, 12, 20, 0, 0)
	data := ics(
		vevent("UID:s", "SUMMARY:standup", "DTSTART;TZID=Europe/Moscow:20261201T090000", "RRULE:FREQ=WEEKLY"),
		// the 8th was moved to the 9th, 11:00
		vevent("UID:s", "SUMMARY:standup moved", "RECURRENCE-ID;TZID=Europe/Moscow:20261208T090000", "DTSTART;TZID=Europe/Moscow:20261209T110000", "DTEND;TZID=Europe/Moscow:20261209T113000"),
	)
	got := strings.Join(starts(expand(t, data, from, to)), "|")
	if got != "12-01 09:00 standup|12-09 11:00 standup moved|12-15 09:00 standup" {
		t.Fatal(got)
	}

	evs, _ := ParseICS(ics(vevent("UID:x", "SUMMARY:odd", "DTSTART;TZID=Europe/Moscow:20261201T090000", "RRULE:FREQ=MONTHLY;BYSETPOS=1;BYDAY=MO,TU")), moscow)
	occ, warns := Expand(evs, from, day(2027, 6, 1, 0, 0))
	if len(occ) != 1 || len(warns) != 1 || !strings.Contains(warns[0], "BYSETPOS") {
		t.Fatalf("unsupported rules must degrade to one date and a warning: %v %v", starts(occ), warns)
	}
}

func TestRecurrenceKeepsWallClockAcrossDST(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	data := ics(vevent("UID:d", "SUMMARY:e", "DTSTART;TZID=Europe/Berlin:20260320T090000", "RRULE:FREQ=WEEKLY;COUNT=3")) // DST starts on 29 March
	evs, _ := ParseICS(data, moscow)
	occ, _ := Expand(evs, time.Date(2026, 3, 1, 0, 0, 0, 0, berlin), time.Date(2026, 5, 1, 0, 0, 0, 0, berlin))
	if len(occ) != 3 {
		t.Fatal(len(occ))
	}
	for _, o := range occ {
		if o.Start.In(berlin).Hour() != 9 {
			t.Fatalf("wall clock time must stay 09:00 in Berlin: %v", o.Start.In(berlin))
		}
	}
}

func TestExternalCalendarTool(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/secret-token/basic.ics" {
			w.Write([]byte(ics(vevent("UID:1", "SUMMARY:Лекция", "LOCATION:Ауд. 5", "DTSTART;TZID=Europe/Moscow:20261208T100000", "DTEND;TZID=Europe/Moscow:20261208T113000"))))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	now := fixedNow()
	ext := &ExternalCalendars{URLs: []string{srv.URL + "/secret-token/basic.ics", srv.URL + "/missing.ics"}, Loc: moscow, Now: func() time.Time { return now }}
	reg := tools.NewRegistry()
	ext.Register(reg, &Planner{Loc: moscow, Now: fixedNow})

	out := reg.Execute(context.Background(), "external_calendar", `{}`)
	if !strings.Contains(out, "2026-12-08 Tue 10:00–11:30  Лекция  @ Ауд. 5") {
		t.Fatal(out)
	}
	if !strings.Contains(out, "calendar 2: server answered HTTP 404") {
		t.Fatalf("a broken calendar must be reported, not hide the others: %s", out)
	}
	if strings.Contains(out, "secret-token") || strings.Contains(out, srv.URL) {
		t.Fatalf("the URL is a secret: %s", out)
	}
	before := hits
	reg.Execute(context.Background(), "external_calendar", `{"from":"2026-12-08"}`)
	if hits != before+1 { // only the broken calendar is asked again, the good one is cached
		t.Fatalf("downloads must be cached for a few minutes (%d new requests)", hits-before)
	}

	srv.Close()
	ext2 := &ExternalCalendars{URLs: []string{srv.URL + "/secret-token/basic.ics"}, Loc: moscow}
	reg2 := tools.NewRegistry()
	ext2.Register(reg2, &Planner{Loc: moscow, Now: fixedNow})
	if out := reg2.Execute(context.Background(), "external_calendar", `{}`); strings.Contains(out, "secret-token") {
		t.Fatalf("network errors must not leak the URL: %s", out)
	}
}
