package cron

import (
	"testing"
	"time"
)

func TestNext(t *testing.T) {
	loc, _ := time.LoadLocation("UTC")
	base := time.Date(2026, 12, 20, 10, 7, 30, 0, loc) // Sunday
	cases := []struct{ expr, want string }{
		{"* * * * *", "2026-12-20T10:08:00Z"},
		{"*/15 * * * *", "2026-12-20T10:15:00Z"},
		{"0 9 * * MON-FRI", "2026-12-21T09:00:00Z"},
		{"30 2 1 * *", "2027-01-01T02:30:00Z"},
		{"@daily", "2026-12-21T00:00:00Z"},
		{"0 12 * * 7", "2026-12-20T12:00:00Z"},
		{"5/20 10 * * *", "2026-12-20T10:25:00Z"},
		{"0 0 29 2 *", "2028-02-29T00:00:00Z"},
	}
	for _, c := range cases {
		s, err := Parse(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		got := s.Next(base).Format(time.RFC3339)
		if got != c.want {
			t.Errorf("%s: got %s want %s", c.expr, got, c.want)
		}
	}
	for _, bad := range []string{"* * * *", "60 * * * *", "* * 0 * *", "*/0 * * * *", "a b c d e"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q: expected error", bad)
		}
	}
}
