// Package cron parses standard 5-field cron expressions and computes next run times.
//
// Supported: "*", numbers, ranges "1-5", steps "*/10" and "1-30/5", lists "1,15,30",
// month/day names (JAN..DEC, SUN..SAT), and macros @yearly @monthly @weekly @daily @hourly.
// Fields: minute hour day-of-month month day-of-week (0 or 7 = Sunday).
package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed cron expression.
type Schedule struct {
	minute, hour, dom, month, dow uint64
	domStar, dowStar              bool
	expr                          string
}

var macros = map[string]string{
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
	"@monthly":  "0 0 1 * *",
	"@weekly":   "0 0 * * 0",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@hourly":   "0 * * * *",
}

var monthNames = map[string]int{"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6,
	"JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12}
var dowNames = map[string]int{"SUN": 0, "MON": 1, "TUE": 2, "WED": 3, "THU": 4, "FRI": 5, "SAT": 6}

// Parse parses a cron expression.
func Parse(expr string) (*Schedule, error) {
	e := strings.TrimSpace(expr)
	if m, ok := macros[strings.ToLower(e)]; ok {
		e = m
	}
	f := strings.Fields(e)
	if len(f) != 5 {
		return nil, fmt.Errorf("cron: expected 5 fields (minute hour day month weekday), got %d", len(f))
	}
	s := &Schedule{expr: strings.TrimSpace(expr)}
	var err error
	if s.minute, _, err = field(f[0], 0, 59, nil); err != nil {
		return nil, fmt.Errorf("cron minute: %w", err)
	}
	if s.hour, _, err = field(f[1], 0, 23, nil); err != nil {
		return nil, fmt.Errorf("cron hour: %w", err)
	}
	if s.dom, s.domStar, err = field(f[2], 1, 31, nil); err != nil {
		return nil, fmt.Errorf("cron day-of-month: %w", err)
	}
	if s.month, _, err = field(f[3], 1, 12, monthNames); err != nil {
		return nil, fmt.Errorf("cron month: %w", err)
	}
	if s.dow, s.dowStar, err = field(f[4], 0, 7, dowNames); err != nil {
		return nil, fmt.Errorf("cron day-of-week: %w", err)
	}
	if s.dow&(1<<7) != 0 { // 7 == Sunday
		s.dow |= 1
		s.dow &^= 1 << 7
	}
	return s, nil
}

func (s *Schedule) String() string { return s.expr }

func field(spec string, lo, hi int, names map[string]int) (uint64, bool, error) {
	var mask uint64
	star := spec == "*" || spec == "?"
	for _, part := range strings.Split(spec, ",") {
		step := 1
		if i := strings.Index(part, "/"); i >= 0 {
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return 0, false, fmt.Errorf("bad step %q", part)
			}
			step = n
			part = part[:i]
		}
		var a, b int
		switch {
		case part == "*" || part == "?":
			a, b = lo, hi
		case strings.Contains(part, "-"):
			p := strings.SplitN(part, "-", 2)
			var err error
			if a, err = num(p[0], names); err != nil {
				return 0, false, err
			}
			if b, err = num(p[1], names); err != nil {
				return 0, false, err
			}
		default:
			n, err := num(part, names)
			if err != nil {
				return 0, false, err
			}
			a, b = n, n
			if step > 1 { // "5/10" means 5-hi/10
				b = hi
			}
		}
		if a < lo || b > hi || a > b {
			return 0, false, fmt.Errorf("value out of range %d-%d in %q", lo, hi, spec)
		}
		for v := a; v <= b; v += step {
			mask |= 1 << uint(v)
		}
	}
	return mask, star, nil
}

func num(s string, names map[string]int) (int, error) {
	if names != nil {
		if v, ok := names[strings.ToUpper(s)]; ok {
			return v, nil
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("bad value %q", s)
	}
	return n, nil
}

// Next returns the first activation time strictly after t, in t's location.
// It returns the zero time if none is found within 5 years.
func (s *Schedule) Next(t time.Time) time.Time {
	loc := t.Location()
	t = t.Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		if s.month&(1<<uint(t.Month())) == 0 {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !s.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if s.hour&(1<<uint(t.Hour())) == 0 {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if s.minute&(1<<uint(t.Minute())) == 0 {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

func (s *Schedule) dayMatches(t time.Time) bool {
	domOK := s.dom&(1<<uint(t.Day())) != 0
	dowOK := s.dow&(1<<uint(t.Weekday())) != 0
	// Classic cron semantics: if both fields are restricted, either may match.
	if s.domStar || s.dowStar {
		return domOK && dowOK
	}
	return domOK || dowOK
}
