package skills

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"assistant/internal/tools"
)

// ExternalCalendars reads calendars published as .ics URLs (for example the
// "secret address in iCal format" of a Google calendar). The URLs are secrets:
// they are never shown to the model or written to logs.
type ExternalCalendars struct {
	URLs  []string
	Loc   *time.Location
	Now   func() time.Time
	HTTP  *http.Client
	TTL   time.Duration // how long a downloaded file is reused (default 5 min)
	mu    sync.Mutex
	cache map[int]cached
}

type cached struct {
	at   time.Time
	data string
}

func (e *ExternalCalendars) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *ExternalCalendars) fetch(ctx context.Context, i int) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ttl := e.TTL
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	if c, ok := e.cache[i]; ok && e.now().Sub(c.at) < ttl {
		return c.data, nil
	}
	u := strings.Replace(e.URLs[i], "webcal://", "https://", 1)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", fmt.Errorf("calendar %d: invalid URL", i+1)
	}
	client := e.HTTP
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("calendar %d: download failed (%s)", i+1, redactURLError(err, e.URLs[i]))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("calendar %d: server answered HTTP %d", i+1, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", fmt.Errorf("calendar %d: %v", i+1, err)
	}
	if !strings.Contains(string(data), "BEGIN:VCALENDAR") {
		return "", fmt.Errorf("calendar %d: the URL did not return an iCalendar file", i+1)
	}
	if e.cache == nil {
		e.cache = map[int]cached{}
	}
	e.cache[i] = cached{e.now(), string(data)}
	return string(data), nil
}

func redactURLError(err error, url string) string {
	return strings.ReplaceAll(err.Error(), url, "<calendar url>")
}

// Register adds the external_calendar tool.
func (e *ExternalCalendars) Register(reg *tools.Registry, p *Planner) {
	reg.Register("external_calendar",
		"Read events from the user's external calendars (read only). from and to are local dates or times (default: today and the next 7 days). Recurring events are expanded.",
		`{"type":"object","properties":{"from":{"type":"string"},"to":{"type":"string"}}}`,
		func(ctx context.Context, args json.RawMessage) (string, error) {
			from, to, err := p.period(args)
			if err != nil {
				return "", err
			}
			var all []Occurrence
			var notes []string
			for i := range e.URLs {
				data, err := e.fetch(ctx, i)
				if err != nil {
					notes = append(notes, err.Error())
					continue
				}
				events, warns := ParseICS(data, e.Loc)
				occ, w2 := Expand(events, from, to)
				all = append(all, occ...)
				notes = append(notes, warns...)
				notes = append(notes, w2...)
			}
			var b strings.Builder
			sortOccurrences(all)
			for _, o := range all {
				fmt.Fprintf(&b, "%s  %s", fmtRange(o.Start, o.End, o.AllDay, e.Loc), o.Summary)
				if o.Location != "" {
					fmt.Fprintf(&b, "  @ %s", o.Location)
				}
				b.WriteString("\n")
			}
			if len(all) == 0 {
				fmt.Fprintf(&b, "no events between %s and %s\n", fmtTime(from, e.Loc), fmtTime(to, e.Loc))
			}
			for _, n := range dedupe(notes) {
				fmt.Fprintf(&b, "note: %s\n", n)
			}
			return b.String(), nil
		})
}

func sortOccurrences(o []Occurrence) {
	for i := 1; i < len(o); i++ { // insertion sort: lists are short and mostly sorted
		for j := i; j > 0 && o[j].Start.Before(o[j-1].Start); j-- {
			o[j], o[j-1] = o[j-1], o[j]
		}
	}
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ICSEvent is one VEVENT of an iCalendar file.
type ICSEvent struct {
	UID, Summary, Location, Description string
	Start, End                          time.Time // in the event's own zone
	AllDay                              bool
	RRule                               string
	ExDates                             []time.Time
	RecurrenceID                        time.Time // set for an edited single occurrence of a series
	Cancelled                           bool
}

// ParseICS reads the events of an .ics file. Zones that cannot be resolved
// fall back to def and are reported in warnings.
func ParseICS(data string, def *time.Location) (events []ICSEvent, warnings []string) {
	var cur *ICSEvent
	warned := map[string]bool{}
	loc := func(tzid string) *time.Location {
		if tzid == "" {
			return def
		}
		l, err := time.LoadLocation(tzid)
		if err != nil {
			if !warned[tzid] {
				warned[tzid] = true
				warnings = append(warnings, fmt.Sprintf("unknown time zone %q, treated as %s", tzid, def))
			}
			return def
		}
		return l
	}
	for _, line := range unfold(data) {
		switch {
		case strings.EqualFold(line, "BEGIN:VEVENT"):
			cur = &ICSEvent{}
			continue
		case strings.EqualFold(line, "END:VEVENT"):
			if cur != nil && !cur.Start.IsZero() {
				if cur.End.IsZero() {
					if cur.AllDay {
						cur.End = cur.Start.AddDate(0, 0, 1)
					} else {
						cur.End = cur.Start
					}
				}
				events = append(events, *cur)
			}
			cur = nil
			continue
		}
		if cur == nil {
			continue
		}
		name, params, value := splitProp(line)
		switch name {
		case "UID":
			cur.UID = value
		case "SUMMARY":
			cur.Summary = unescapeText(value)
		case "LOCATION":
			cur.Location = unescapeText(value)
		case "DESCRIPTION":
			cur.Description = unescapeText(value)
		case "STATUS":
			cur.Cancelled = strings.EqualFold(value, "CANCELLED")
		case "RRULE":
			cur.RRule = value
		case "DTSTART", "DTEND", "RECURRENCE-ID":
			t, allDay, ok := parseICSTime(value, loc(params["TZID"]))
			if !ok {
				continue
			}
			switch name {
			case "DTSTART":
				cur.Start, cur.AllDay = t, allDay
			case "DTEND":
				cur.End = t
			default:
				cur.RecurrenceID = t
			}
		case "EXDATE":
			l := loc(params["TZID"])
			for _, v := range strings.Split(value, ",") {
				if t, _, ok := parseICSTime(v, l); ok {
					cur.ExDates = append(cur.ExDates, t)
				}
			}
		}
	}
	return events, warnings
}

// unfold joins continuation lines (starting with a space or tab).
func unfold(data string) []string {
	data = strings.ReplaceAll(strings.ReplaceAll(data, "\r\n", "\n"), "\r", "\n")
	var out []string
	for _, l := range strings.Split(data, "\n") {
		if (strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t")) && len(out) > 0 {
			out[len(out)-1] += l[1:]
		} else if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// splitProp splits "NAME;P1=V1;P2=V2:value" (colons inside quoted parameter
// values are respected).
func splitProp(line string) (name string, params map[string]string, value string) {
	inQuote, colon := false, -1
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			inQuote = !inQuote
		case ':':
			if !inQuote {
				colon = i
			}
		}
		if colon >= 0 {
			break
		}
	}
	if colon < 0 {
		return strings.ToUpper(line), nil, ""
	}
	head, value := line[:colon], line[colon+1:]
	parts := strings.Split(head, ";")
	name = strings.ToUpper(parts[0])
	params = map[string]string{}
	for _, p := range parts[1:] {
		if k, v, ok := strings.Cut(p, "="); ok {
			params[strings.ToUpper(k)] = strings.Trim(v, `"`)
		}
	}
	return name, params, value
}

func parseICSTime(v string, loc *time.Location) (t time.Time, allDay, ok bool) {
	v = strings.TrimSpace(v)
	switch {
	case len(v) == 8:
		t, err := time.ParseInLocation("20060102", v, loc)
		return t, true, err == nil
	case strings.HasSuffix(v, "Z"):
		t, err := time.Parse("20060102T150405Z", v)
		return t, false, err == nil
	default:
		t, err := time.ParseInLocation("20060102T150405", v, loc)
		return t, false, err == nil
	}
}

func unescapeText(s string) string {
	r := strings.NewReplacer(`\n`, "\n", `\N`, "\n", `\,`, ",", `\;`, ";", `\\`, `\`)
	return r.Replace(s)
}

// Occurrence is one concrete instance of an event.
type Occurrence struct {
	Summary, Location, Description string
	Start, End                     time.Time
	AllDay                         bool
}

const maxIterations = 20000

// Expand returns the occurrences that overlap [from, to), recurring events
// included, ordered by start. Recurrence rules with unsupported parts give
// only the first instance plus a warning.
func Expand(events []ICSEvent, from, to time.Time) (out []Occurrence, warnings []string) {
	overridden := map[string]bool{} // uid + original start of edited occurrences
	for _, e := range events {
		if !e.RecurrenceID.IsZero() {
			overridden[e.UID+"|"+e.RecurrenceID.UTC().Format(time.RFC3339)] = true
		}
	}
	add := func(e ICSEvent, start time.Time) {
		end := start.Add(e.End.Sub(e.Start))
		if e.AllDay { // keep whole days whatever DST does
			days := int(e.End.Sub(e.Start).Hours()/24 + 0.5)
			end = start.AddDate(0, 0, days)
		}
		if start.Before(to) && (end.After(from) || (end.Equal(start) && !start.Before(from))) {
			out = append(out, Occurrence{e.Summary, e.Location, e.Description, start, end, e.AllDay})
		}
	}
	warned := map[string]bool{}
	for _, e := range events {
		if e.Cancelled {
			continue
		}
		if e.RRule == "" || !e.RecurrenceID.IsZero() {
			add(e, e.Start)
			continue
		}
		rule, err := parseRRule(e.RRule)
		if err != nil {
			if !warned[e.UID] {
				warned[e.UID] = true
				warnings = append(warnings, fmt.Sprintf("%q: %v; only its first date is shown", e.Summary, err))
			}
			add(e, e.Start)
			continue
		}
		skip := map[string]bool{}
		for _, x := range e.ExDates {
			skip[x.UTC().Format(time.RFC3339)] = true
		}
		for _, start := range rule.occurrences(e.Start, to) {
			key := start.UTC().Format(time.RFC3339)
			if skip[key] || overridden[e.UID+"|"+key] {
				continue
			}
			add(e, start)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out, warnings
}

type rrule struct {
	freq     string
	interval int
	count    int
	until    time.Time
	byDay    []dayRule
	byMonDay []int
}

type dayRule struct {
	n       int // 0 = every, 1 = first, -1 = last ...
	weekday time.Weekday
}

var weekdays = map[string]time.Weekday{"SU": time.Sunday, "MO": time.Monday, "TU": time.Tuesday, "WE": time.Wednesday, "TH": time.Thursday, "FR": time.Friday, "SA": time.Saturday}

func parseRRule(s string) (*rrule, error) {
	r := &rrule{interval: 1}
	for _, part := range strings.Split(s, ";") {
		k, v, _ := strings.Cut(part, "=")
		switch strings.ToUpper(k) {
		case "FREQ":
			r.freq = strings.ToUpper(v)
			if r.freq != "DAILY" && r.freq != "WEEKLY" && r.freq != "MONTHLY" && r.freq != "YEARLY" {
				return nil, fmt.Errorf("recurrence FREQ=%s is not supported", v)
			}
		case "INTERVAL":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("bad INTERVAL")
			}
			r.interval = n
		case "COUNT":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("bad COUNT")
			}
			r.count = n
		case "UNTIL":
			t, _, ok := parseICSTime(v, time.UTC)
			if !ok {
				return nil, fmt.Errorf("bad UNTIL")
			}
			r.until = t
			if len(v) == 8 { // a date: the whole last day counts
				r.until = t.AddDate(0, 0, 1)
			}
		case "BYDAY":
			for _, d := range strings.Split(v, ",") {
				if len(d) < 2 {
					return nil, fmt.Errorf("bad BYDAY")
				}
				wd, ok := weekdays[strings.ToUpper(d[len(d)-2:])]
				if !ok {
					return nil, fmt.Errorf("bad BYDAY")
				}
				n := 0
				if prefix := d[:len(d)-2]; prefix != "" {
					var err error
					if n, err = strconv.Atoi(prefix); err != nil {
						return nil, fmt.Errorf("bad BYDAY")
					}
				}
				r.byDay = append(r.byDay, dayRule{n, wd})
			}
		case "BYMONTHDAY":
			for _, d := range strings.Split(v, ",") {
				n, err := strconv.Atoi(d)
				if err != nil || n == 0 || n > 31 || n < -31 {
					return nil, fmt.Errorf("bad BYMONTHDAY")
				}
				r.byMonDay = append(r.byMonDay, n)
			}
		case "WKST", "":
		default:
			return nil, fmt.Errorf("recurrence part %s is not supported", k)
		}
	}
	if r.freq == "" {
		return nil, fmt.Errorf("RRULE without FREQ")
	}
	return r, nil
}

// occurrences lists the starts from dtstart up to (not including) limit,
// honoring COUNT and UNTIL. Wall-clock time in the event's zone is preserved.
func (r *rrule) occurrences(dtstart, limit time.Time) []time.Time {
	var out []time.Time
	emit := func(t time.Time) bool { // false = stop
		if t.Before(dtstart) {
			return true
		}
		if !r.until.IsZero() && t.After(r.until) {
			return false
		}
		if !t.Before(limit) {
			return false
		}
		out = append(out, t)
		return r.count == 0 || len(out) < r.count
	}
	at := func(y int, m time.Month, d int) time.Time {
		return time.Date(y, m, d, dtstart.Hour(), dtstart.Minute(), dtstart.Second(), 0, dtstart.Location())
	}
	for i := 0; i < maxIterations; i++ {
		k := i * r.interval
		var batch []time.Time
		var periodStart time.Time
		switch r.freq {
		case "DAILY":
			periodStart = dtstart.AddDate(0, 0, k)
			batch = []time.Time{periodStart}
		case "WEEKLY":
			// weeks start on Monday
			offset := (int(dtstart.Weekday()) + 6) % 7
			monday := dtstart.AddDate(0, 0, -offset+7*k)
			periodStart = at(monday.Year(), monday.Month(), monday.Day())
			days := r.byDay
			if len(days) == 0 {
				days = []dayRule{{0, dtstart.Weekday()}}
			}
			for _, d := range days {
				n := (int(d.weekday) + 6) % 7
				day := monday.AddDate(0, 0, n)
				batch = append(batch, at(day.Year(), day.Month(), day.Day()))
			}
			sort.Slice(batch, func(a, b int) bool { return batch[a].Before(batch[b]) })
		case "MONTHLY":
			first := time.Date(dtstart.Year(), dtstart.Month()+time.Month(k), 1, 0, 0, 0, 0, dtstart.Location())
			periodStart = first
			batch = r.monthDays(first, dtstart, at)
		case "YEARLY":
			y := dtstart.Year() + k
			if dtstart.Month() == time.February && dtstart.Day() == 29 && !isLeap(y) {
				periodStart = time.Date(y, 1, 1, 0, 0, 0, 0, dtstart.Location())
				break
			}
			periodStart = at(y, dtstart.Month(), dtstart.Day())
			batch = []time.Time{periodStart}
		}
		if !periodStart.Before(limit) {
			break
		}
		for _, t := range batch {
			if !emit(t) {
				return out
			}
		}
	}
	return out
}

func isLeap(y int) bool { return y%4 == 0 && (y%100 != 0 || y%400 == 0) }

// monthDays returns the occurrence dates of one month.
func (r *rrule) monthDays(first, dtstart time.Time, at func(int, time.Month, int) time.Time) []time.Time {
	y, m := first.Year(), first.Month()
	last := time.Date(y, m+1, 0, 0, 0, 0, 0, first.Location()).Day()
	days := map[int]bool{}
	switch {
	case len(r.byDay) > 0:
		for _, d := range r.byDay {
			var match []int
			for day := 1; day <= last; day++ {
				if time.Date(y, m, day, 0, 0, 0, 0, first.Location()).Weekday() == d.weekday {
					match = append(match, day)
				}
			}
			switch {
			case d.n == 0:
				for _, day := range match {
					days[day] = true
				}
			case d.n > 0 && d.n <= len(match):
				days[match[d.n-1]] = true
			case d.n < 0 && -d.n <= len(match):
				days[match[len(match)+d.n]] = true
			}
		}
	case len(r.byMonDay) > 0:
		for _, d := range r.byMonDay {
			if d < 0 {
				d = last + d + 1
			}
			if d >= 1 && d <= last {
				days[d] = true
			}
		}
	default:
		if dtstart.Day() <= last { // months without that day are skipped
			days[dtstart.Day()] = true
		}
	}
	var out []time.Time
	for day := 1; day <= last; day++ {
		if days[day] {
			out = append(out, at(y, m, day))
		}
	}
	return out
}
