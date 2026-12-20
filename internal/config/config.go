// Package config loads /etc/deferra/deferra.conf (simple "key = value" format).
package config

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultPath is where install.sh puts the config file.
const DefaultPath = "/etc/deferra/deferra.conf"

// Config holds all service settings.
type Config struct {
	Path string `json:"-"`

	Listen              string        `json:"listen"`                // host:port, loopback only
	Token               string        `json:"-"`                     // API token (Authorization: Bearer ...)
	DataDir             string        `json:"data_dir"`              // where jobs.db lives
	Timezone            string        `json:"timezone"`              // used for times without offset and for cron
	Workers             int           `json:"workers"`               // parallel deliveries
	RequestTimeout      time.Duration `json:"request_timeout"`       // default per-request timeout
	MaxAttempts         int           `json:"max_attempts"`          // default attempts (1 = no retries)
	RetryBackoff        time.Duration `json:"retry_backoff"`         // first retry delay, doubles each time
	RetryMaxBackoff     time.Duration `json:"retry_max_backoff"`     // cap for retry delay
	RetryOn5xx          bool          `json:"retry_on_5xx"`          // also retry when target answers 5xx
	SigningSecret       string        `json:"-"`                     // HMAC-SHA256 secret for X-Deferra-Signature
	AllowPrivateTargets bool          `json:"allow_private_targets"` // allow targets in localhost/LAN
	MissedPolicy        string        `json:"missed_policy"`         // run | skip — jobs whose time passed while down
	Retention           time.Duration `json:"retention"`             // keep finished jobs this long
	MaxPayloadBytes     int64         `json:"max_payload_bytes"`     // max size of one job's payload
	MaxResponseBytes    int64         `json:"max_response_bytes"`    // how much of a response body to keep
	LogLevel            string        `json:"log_level"`             // info | debug
	Version             string        `json:"-"`

	Loc *time.Location `json:"-"`
}

// Defaults returns a config with default values.
func Defaults() *Config {
	return &Config{
		Listen:              "127.0.0.1:7979",
		DataDir:             "/var/lib/deferra",
		Timezone:            "Local",
		Workers:             16,
		RequestTimeout:      30 * time.Second,
		MaxAttempts:         5,
		RetryBackoff:        30 * time.Second,
		RetryMaxBackoff:     time.Hour,
		RetryOn5xx:          false,
		AllowPrivateTargets: true,
		MissedPolicy:        "run",
		Retention:           7 * 24 * time.Hour,
		MaxPayloadBytes:     1 << 20,
		MaxResponseBytes:    2048,
		LogLevel:            "info",
	}
}

// Load reads the file at path over the defaults. A missing file is an error.
func Load(path string) (*Config, error) {
	c := Defaults()
	c.Path = path
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	ln := 0
	for sc.Scan() {
		ln++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d: expected key = value", path, ln)
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if err := c.set(k, v); err != nil {
			return nil, fmt.Errorf("%s:%d: %s: %w", path, ln, k, err)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return c, c.Validate()
}

func (c *Config) set(k, v string) error {
	var err error
	switch k {
	case "listen":
		c.Listen = v
	case "token":
		c.Token = v
	case "data_dir":
		c.DataDir = v
	case "timezone":
		c.Timezone = v
	case "workers":
		c.Workers, err = strconv.Atoi(v)
	case "request_timeout":
		c.RequestTimeout, err = time.ParseDuration(v)
	case "max_attempts":
		c.MaxAttempts, err = strconv.Atoi(v)
	case "retry_backoff":
		c.RetryBackoff, err = time.ParseDuration(v)
	case "retry_max_backoff":
		c.RetryMaxBackoff, err = time.ParseDuration(v)
	case "retry_on_5xx":
		c.RetryOn5xx, err = strconv.ParseBool(v)
	case "signing_secret":
		c.SigningSecret = v
	case "allow_private_targets":
		c.AllowPrivateTargets, err = strconv.ParseBool(v)
	case "missed_policy":
		c.MissedPolicy = strings.ToLower(v)
	case "retention":
		c.Retention, err = ParseDuration(v)
	case "max_payload_bytes":
		c.MaxPayloadBytes, err = strconv.ParseInt(v, 10, 64)
	case "max_response_bytes":
		c.MaxResponseBytes, err = strconv.ParseInt(v, 10, 64)
	case "log_level":
		c.LogLevel = strings.ToLower(v)
	default:
		// Unknown keys are ignored so that older binaries accept newer configs.
	}
	return err
}

// Validate checks values and resolves the timezone.
func (c *Config) Validate() error {
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("listen: bad port %q", port)
	}
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("listen: %q is not a loopback address; Deferra only accepts local clients (use 127.0.0.1 or ::1)", host)
		}
	}
	if c.Workers < 1 {
		c.Workers = 1
	}
	if c.MaxAttempts < 1 {
		c.MaxAttempts = 1
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = 30 * time.Second
	}
	if c.MissedPolicy != "run" && c.MissedPolicy != "skip" {
		return fmt.Errorf("missed_policy must be run or skip")
	}
	loc, err := LoadLocation(c.Timezone)
	if err != nil {
		return fmt.Errorf("timezone: %w", err)
	}
	c.Loc = loc
	return nil
}

// Port returns the TCP port the service listens on.
func (c *Config) Port() string {
	_, p, _ := net.SplitHostPort(c.Listen)
	return p
}

// LoadLocation is time.LoadLocation with "" and "Local" meaning the server zone.
func LoadLocation(name string) (*time.Location, error) {
	if name == "" || strings.EqualFold(name, "local") {
		return time.Local, nil
	}
	return time.LoadLocation(name)
}

// ParseDuration accepts Go durations plus a "d" (days) suffix, e.g. "7d", "36h".
func ParseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "d") {
		n, err := strconv.ParseFloat(strings.TrimSuffix(s, "d"), 64)
		if err != nil {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		return time.Duration(n * float64(24*time.Hour)), nil
	}
	return time.ParseDuration(s)
}

// Public returns settings safe to show (no token or secret).
func (c *Config) Public() map[string]any {
	return map[string]any{
		"listen":                c.Listen,
		"data_dir":              c.DataDir,
		"timezone":              c.Timezone,
		"workers":               c.Workers,
		"request_timeout":       c.RequestTimeout.String(),
		"max_attempts":          c.MaxAttempts,
		"retry_backoff":         c.RetryBackoff.String(),
		"retry_max_backoff":     c.RetryMaxBackoff.String(),
		"retry_on_5xx":          c.RetryOn5xx,
		"allow_private_targets": c.AllowPrivateTargets,
		"missed_policy":         c.MissedPolicy,
		"retention":             c.Retention.String(),
		"max_payload_bytes":     c.MaxPayloadBytes,
		"max_response_bytes":    c.MaxResponseBytes,
		"log_level":             c.LogLevel,
		"token_set":             c.Token != "",
		"signing_enabled":       c.SigningSecret != "",
	}
}
