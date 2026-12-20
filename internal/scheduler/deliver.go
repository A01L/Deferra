package scheduler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/A01L/Deferra/internal/config"
	"github.com/A01L/Deferra/internal/job"
)

type deliverer struct {
	cfg    *config.Config
	client *http.Client
	ua     string
}

type result struct {
	started      time.Time
	dur          time.Duration
	code         int
	err          string
	body         string
	ctxCancelled bool
}

func newDeliverer(cfg *config.Config, version string) *deliverer {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if !cfg.AllowPrivateTargets {
		// Checked after DNS resolution, so a public name pointing to 127.0.0.1 is refused too.
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip := net.ParseIP(host); ip != nil && job.IsPrivateIP(ip) {
				return fmt.Errorf("target resolves to private address %s (allow_private_targets = false)", ip)
			}
			return nil
		}
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &deliverer{
		cfg: cfg,
		ua:  "Deferra/" + version,
		client: &http.Client{
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				return nil
			},
		},
	}
}

// buildRequest turns a job into an HTTP request.
func (d *deliverer) buildRequest(ctx context.Context, j *job.Job) (*http.Request, error) {
	target := j.URL
	var body io.Reader
	hasBody := false
	switch j.Method {
	case http.MethodGet, http.MethodHead:
		if len(j.Payload) > 0 {
			u, err := url.Parse(target)
			if err != nil {
				return nil, err
			}
			q := u.Query()
			addQuery(q, j.Payload)
			u.RawQuery = q.Encode()
			target = u.String()
		}
	default:
		if len(j.Payload) > 0 {
			body = bytes.NewReader(j.Payload)
			hasBody = true
		}
	}
	req, err := http.NewRequestWithContext(ctx, j.Method, target, body)
	if err != nil {
		return nil, err
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("User-Agent", d.ua)
	req.Header.Set("Accept", "*/*")
	if hasBody {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	for k, v := range j.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("X-Deferra-Job-Id", j.ID)
	req.Header.Set("X-Deferra-Attempt", strconv.Itoa(j.Attempt))
	req.Header.Set("X-Deferra-Run", strconv.Itoa(j.Runs+1))
	req.Header.Set("X-Deferra-Timestamp", ts)
	if j.Key != "" {
		req.Header.Set("X-Deferra-Key", j.Key)
	}
	if d.cfg.SigningSecret != "" {
		req.Header.Set("X-Deferra-Signature", "sha256="+Sign(d.cfg.SigningSecret, ts, j.Payload))
	}
	return req, nil
}

// Sign computes hex(HMAC-SHA256(secret, timestamp + "." + payload)).
func Sign(secret, ts string, payload []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts))
	m.Write([]byte("."))
	m.Write(payload)
	return hex.EncodeToString(m.Sum(nil))
}

// addQuery flattens a JSON payload into query parameters.
// Objects: each top-level key becomes a parameter (nested values are sent as JSON text).
// Anything else is sent as payload=<json>.
func addQuery(q url.Values, payload json.RawMessage) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil {
		q.Set("payload", string(payload))
		return
	}
	for k, raw := range obj {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			q.Set(k, s)
			continue
		}
		var arr []json.RawMessage
		if json.Unmarshal(raw, &arr) == nil {
			ok := true
			var vals []string
			for _, a := range arr {
				var sv string
				if json.Unmarshal(a, &sv) == nil {
					vals = append(vals, sv)
				} else if len(a) > 0 && a[0] != '{' && a[0] != '[' {
					vals = append(vals, string(a))
				} else {
					ok = false
					break
				}
			}
			if ok {
				q[k] = vals
				continue
			}
		}
		if string(raw) == "null" {
			q.Set(k, "")
			continue
		}
		q.Set(k, string(raw)) // numbers, bools, nested objects as JSON
	}
}

func (d *deliverer) deliver(parent context.Context, j *job.Job) result {
	res := result{started: time.Now().UTC()}
	timeout := time.Duration(j.Timeout)
	if timeout <= 0 {
		timeout = d.cfg.RequestTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	req, err := d.buildRequest(ctx, j)
	if err != nil {
		res.err = "build request: " + err.Error()
		return res
	}
	resp, err := d.client.Do(req)
	res.dur = time.Since(res.started)
	if err != nil {
		if parent.Err() != nil {
			res.ctxCancelled = true
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			res.err = fmt.Sprintf("timeout after %s", timeout)
		} else {
			res.err = cleanErr(err)
		}
		return res
	}
	defer resp.Body.Close()
	res.code = resp.StatusCode
	if d.cfg.MaxResponseBytes > 0 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, d.cfg.MaxResponseBytes))
		res.body = strings.ToValidUTF8(string(b), "?")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return res
}

func cleanErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err.Error()
}
