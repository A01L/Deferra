// Package job defines the job model and request validation.
package job

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/A01L/Deferra/internal/config"
	"github.com/A01L/Deferra/internal/cron"
)

// Status values.
const (
	StatusScheduled = "scheduled" // waiting for its time
	StatusRunning   = "running"   // being delivered right now
	StatusRetrying  = "retrying"  // last attempt failed, waiting for the next one
	StatusDone      = "done"      // delivered (target answered)
	StatusFailed    = "failed"    // all attempts failed
	StatusCancelled = "cancelled" // cancelled by a client
)

// AllStatuses lists every status in display order.
var AllStatuses = []string{StatusScheduled, StatusRetrying, StatusRunning, StatusDone, StatusFailed, StatusCancelled}

// Pending reports whether the job will still fire.
func Pending(status string) bool {
	return status == StatusScheduled || status == StatusRetrying
}

// Final reports whether the job is finished for good.
func Final(status string) bool {
	return status == StatusDone || status == StatusFailed || status == StatusCancelled
}

// Attempt records one delivery attempt.
type Attempt struct {
	N          int       `json:"n"`
	StartedAt  time.Time `json:"started_at"`
	DurationMs int64     `json:"duration_ms"`
	StatusCode int       `json:"status_code,omitempty"`
	Error      string    `json:"error,omitempty"`
	Response   string    `json:"response,omitempty"` // first bytes of the response body
}

// Job is one scheduled webhook.
type Job struct {
	ID          string            `json:"id"`
	Key         string            `json:"key,omitempty"`  // client idempotency key
	Name        string            `json:"name,omitempty"` // free label for humans
	Tags        []string          `json:"tags,omitempty"`
	URL         string            `json:"url"`
	Method      string            `json:"method"`
	Headers     map[string]string `json:"headers,omitempty"`
	Payload     json.RawMessage   `json:"payload,omitempty"`
	RunAt       time.Time         `json:"run_at"`             // next planned execution (UTC)
	Cron        string            `json:"cron,omitempty"`     // recurring schedule
	Timezone    string            `json:"timezone,omitempty"` // for cron
	Until       *time.Time        `json:"until,omitempty"`    // stop a recurring job after this time
	Timeout     Duration          `json:"timeout"`
	MaxAttempts int               `json:"max_attempts"`
	RetryOn5xx  bool              `json:"retry_on_5xx"`
	Status      string            `json:"status"`
	Attempt     int               `json:"attempt"` // attempts made for the current run
	Runs        int               `json:"runs"`    // completed runs (useful for cron jobs)
	CreatedAt   time.Time         `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
	FinishedAt  *time.Time        `json:"finished_at,omitempty"`
	LastStatus  int               `json:"last_status_code,omitempty"`
	LastError   string            `json:"last_error,omitempty"`
	History     []Attempt         `json:"history,omitempty"` // last attempts, newest last
	Version     int64             `json:"version"`           // bumped on every change
}

// MaxHistory is how many attempts are kept per job.
const MaxHistory = 20

// AddAttempt appends to the history, keeping the last MaxHistory entries.
func (j *Job) AddAttempt(a Attempt) {
	j.History = append(j.History, a)
	if len(j.History) > MaxHistory {
		j.History = j.History[len(j.History)-MaxHistory:]
	}
}

// Duration marshals as a Go duration string ("30s").
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		v, err := config.ParseDuration(s)
		if err != nil {
			return err
		}
		*d = Duration(v)
		return nil
	}
	var n float64
	if err := json.Unmarshal(b, &n); err != nil {
		return errors.New("duration must be a string like \"30s\" or a number of seconds")
	}
	*d = Duration(time.Duration(n * float64(time.Second)))
	return nil
}

// Spec is what a client sends to create or edit a job. All fields are optional on edit.
type Spec struct {
	URL         *string           `json:"url"`
	Method      *string           `json:"method"`
	Headers     map[string]string `json:"headers"`
	Payload     json.RawMessage   `json:"payload"`
	Body        json.RawMessage   `json:"body"`   // alias of payload
	RunAt       json.RawMessage   `json:"run_at"` // RFC3339 string or unix seconds
	Delay       *string           `json:"delay"`  // "10m", "2h", "1d"
	Cron        *string           `json:"cron"`
	Timezone    *string           `json:"timezone"`
	Until       json.RawMessage   `json:"until"`
	Timeout     *Duration         `json:"timeout"`
	MaxAttempts *int              `json:"max_attempts"`
	RetryOn5xx  *bool             `json:"retry_on_5xx"`
	Key         *string           `json:"key"`
	Name        *string           `json:"name"`
	Tags        []string          `json:"tags"`
}

// ValidationError is returned for bad client input (HTTP 400).
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }

func bad(format string, a ...any) error { return &ValidationError{fmt.Sprintf(format, a...)} }

// NormalizeMethod maps user input to an HTTP method.
// UPDATE is accepted as an alias of PATCH, JSON as an alias of POST.
func NormalizeMethod(m string) (string, error) {
	switch u := strings.ToUpper(strings.TrimSpace(m)); u {
	case "", "POST", "JSON":
		return "POST", nil
	case "GET", "PUT", "PATCH", "DELETE", "HEAD":
		return u, nil
	case "UPDATE":
		return "PATCH", nil
	default:
		return "", bad("method %q is not supported (use GET, POST, PUT, PATCH, DELETE)", m)
	}
}

// ParseTime parses RFC3339 / "2006-01-02 15:04[:05]" (in loc) / unix seconds.
func ParseTime(raw json.RawMessage, loc *time.Location) (time.Time, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}, nil
	}
	var n float64
	if err := json.Unmarshal(raw, &n); err == nil {
		return unix(n), nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return time.Time{}, bad("time must be a string or unix seconds")
	}
	return ParseTimeString(s, loc)
}

// ParseTimeString parses a time given as text.
func ParseTimeString(s string, loc *time.Location) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		return unix(n), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, bad("cannot parse time %q (use RFC3339 like 2026-12-21T10:00:00+05:00, \"2026-12-21 10:00\" or unix seconds)", s)
}

func unix(n float64) time.Time {
	if n > 1e12 { // milliseconds
		n /= 1000
	}
	sec := int64(n)
	return time.Unix(sec, int64((n-float64(sec))*1e9)).UTC()
}

// Apply validates spec and writes it into j. create=true requires url and a time.
func Apply(j *Job, s *Spec, cfg *config.Config, create bool, now time.Time) error {
	if s.URL != nil {
		u := strings.TrimSpace(*s.URL)
		if err := CheckURL(u, cfg.AllowPrivateTargets); err != nil {
			return err
		}
		j.URL = u
	} else if create {
		return bad("url is required")
	}
	if s.Method != nil || create {
		m := ""
		if s.Method != nil {
			m = *s.Method
		}
		nm, err := NormalizeMethod(m)
		if err != nil {
			return err
		}
		j.Method = nm
	}
	if s.Headers != nil {
		for k := range s.Headers {
			if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Content-Length") {
				return bad("header %q cannot be set", k)
			}
		}
		j.Headers = s.Headers
	}
	payload := s.Payload
	if len(payload) == 0 {
		payload = s.Body
	}
	if len(payload) > 0 {
		if int64(len(payload)) > cfg.MaxPayloadBytes {
			return bad("payload is larger than %d bytes", cfg.MaxPayloadBytes)
		}
		if !json.Valid(payload) {
			return bad("payload must be valid JSON")
		}
		var cb bytes.Buffer
		if err := json.Compact(&cb, payload); err == nil {
			payload = cb.Bytes()
		}
		if string(payload) == "null" {
			payload = nil
		}
		j.Payload = payload
	}
	if s.Key != nil {
		j.Key = strings.TrimSpace(*s.Key)
	}
	if s.Name != nil {
		j.Name = strings.TrimSpace(*s.Name)
	}
	if s.Tags != nil {
		j.Tags = s.Tags
	}
	if s.Timeout != nil {
		if *s.Timeout <= 0 || time.Duration(*s.Timeout) > 10*time.Minute {
			return bad("timeout must be between 1s and 10m")
		}
		j.Timeout = *s.Timeout
	} else if create {
		j.Timeout = Duration(cfg.RequestTimeout)
	}
	if s.MaxAttempts != nil {
		if *s.MaxAttempts < 1 || *s.MaxAttempts > 100 {
			return bad("max_attempts must be between 1 and 100")
		}
		j.MaxAttempts = *s.MaxAttempts
	} else if create {
		j.MaxAttempts = cfg.MaxAttempts
	}
	if s.RetryOn5xx != nil {
		j.RetryOn5xx = *s.RetryOn5xx
	} else if create {
		j.RetryOn5xx = cfg.RetryOn5xx
	}
	if s.Timezone != nil {
		if _, err := config.LoadLocation(*s.Timezone); err != nil {
			return bad("unknown timezone %q", *s.Timezone)
		}
		j.Timezone = *s.Timezone
	}
	loc := cfg.Loc
	if j.Timezone != "" {
		loc, _ = config.LoadLocation(j.Timezone)
	}
	if len(bytes.TrimSpace(s.Until)) > 0 {
		t, err := ParseTime(s.Until, loc)
		if err != nil {
			return err
		}
		if t.IsZero() {
			j.Until = nil
		} else {
			j.Until = &t
		}
	}

	// --- timing: exactly one of run_at / delay / cron on create ---
	runAt, err := ParseTime(s.RunAt, loc)
	if err != nil {
		return err
	}
	given := 0
	if !runAt.IsZero() {
		given++
	}
	if s.Delay != nil {
		given++
		d, err := config.ParseDuration(*s.Delay)
		if err != nil || d < 0 {
			return bad("bad delay %q (use 30s, 10m, 2h, 1d)", *s.Delay)
		}
		runAt = now.Add(d)
	}
	if s.Cron != nil {
		c := strings.TrimSpace(*s.Cron)
		if c == "" { // turning a recurring job into a one-off
			j.Cron = ""
		} else {
			given++
			sch, err := cron.Parse(c)
			if err != nil {
				return bad("%v", err)
			}
			j.Cron = c
			if runAt.IsZero() {
				runAt = sch.Next(now.In(loc)).UTC()
				if runAt.IsZero() {
					return bad("cron %q never fires", c)
				}
			}
		}
	}
	if create && given == 0 {
		return bad("one of run_at, delay or cron is required")
	}
	if !runAt.IsZero() {
		j.RunAt = runAt.UTC()
	} else if s.Timezone != nil && j.Cron != "" {
		sch, _ := cron.Parse(j.Cron)
		j.RunAt = sch.Next(now.In(loc)).UTC()
	}
	if j.Until != nil && j.RunAt.After(*j.Until) && create {
		return bad("run time is after until")
	}
	return nil
}

// CheckURL validates a target URL. Private/loopback targets are refused unless allowPrivate.
func CheckURL(raw string, allowPrivate bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return bad("url %q is not a valid absolute URL", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return bad("url must start with http:// or https://")
	}
	if u.User != nil {
		return bad("url must not contain user:password@ — use headers instead")
	}
	if allowPrivate {
		return nil
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return bad("url points to localhost; set allow_private_targets = true to allow it")
	}
	if ip := net.ParseIP(host); ip != nil && IsPrivateIP(ip) {
		return bad("url points to a private address; set allow_private_targets = true to allow it")
	}
	return nil
}

// IsPrivateIP reports loopback, private, link-local and unspecified addresses.
func IsPrivateIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() ||
		(ip.To4() != nil && ip.To4()[0] == 100 && ip.To4()[1]&0xC0 == 64) // 100.64.0.0/10 CGNAT
}
