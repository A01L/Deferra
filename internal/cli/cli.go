// Package cli implements the deferra command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/A01L/Deferra/internal/api"
	"github.com/A01L/Deferra/internal/config"
	"github.com/A01L/Deferra/internal/job"
	"github.com/A01L/Deferra/internal/scheduler"
	"github.com/A01L/Deferra/internal/store"
)

// ServiceName is the systemd unit name.
const ServiceName = "deferra"

const helpText = `Deferra %s — delayed and scheduled webhooks for your server.

Your apps send a job to the local API (127.0.0.1 only): a target URL, a time,
an HTTP method and a JSON payload. At that time Deferra sends the payload to the
URL. The answer is logged; network errors and timeouts are retried.

USAGE
  deferra <command> [arguments] [flags]

SERVICE
  status                 Service state, version, port, uptime and job counts
  ports                  Address and port the API listens on
  start | stop | restart Control the systemd service (needs sudo)
  logs [-n 100] [-f]     Service log (journalctl)
  config                 Show the active settings (token hidden)
  token                  Print the API token for your apps (needs sudo)
  check                  Validate the config file
  version                Print the version

JOBS
  count [--status S]     Number of jobs (all statuses, or one)
  list  [flags]          List jobs, newest first
      --status S           scheduled | retrying | running | done | failed | cancelled | pending
      --tag T  --limit N (50)  --offset N  --asc  --all  --json
  get <id> [--json]      Full job status with delivery history
  status <id>            Same as get
  add [flags]            Schedule a job (see JOB FLAGS)
  edit <id> [flags]      Change a scheduled job (only the flags you pass)
  cancel <id>            Cancel a job
  run <id>               Run a job right now (also re-runs a finished one)

JOB FLAGS
  --url URL              Target URL (http/https)
  --method M             GET, POST (default), PUT, PATCH, DELETE.
                         UPDATE = PATCH, JSON = POST with a JSON body
  --at TIME              When: 2026-12-21T10:00:00+05:00, "2026-12-21 10:00"
                         (server timezone) or unix seconds
  --in DURATION          Or after a delay: 30s, 10m, 2h, 1d
  --cron EXPR            Or repeat by cron: "*/5 * * * *", "0 9 * * MON-FRI", @daily
  --tz ZONE              Timezone for --cron and --at without offset (Asia/Almaty)
  --until TIME           Stop a cron job after this time
  --data JSON            Payload, e.g. '{"order":42}', or @file.json
  --header "K: V"        Extra header (repeatable)
  --timeout 30s          Request timeout
  --attempts N           Max attempts (1 = no retries)
  --retry-5xx            Also retry when the target answers 5xx
  --key K                Idempotency key: the same key returns the existing job
  --name TEXT            Label for humans
  --tag T                Tag (repeatable)

GLOBAL FLAGS
  --config PATH          Config file (default %s, or $DEFERRA_CONFIG)

EXAMPLES
  deferra add --url https://example.com/hook --in 10m --data '{"order":42}'
  deferra add --url https://example.com/report --method GET --cron "0 9 * * *" --tz Asia/Almaty
  deferra list --status pending
  deferra get dfr_01JFX3K9Q8T4C2M7ZP6R5W1N0B
  deferra edit dfr_01JFX3K9Q8T4C2M7ZP6R5W1N0B --at "2026-12-25 12:00"
  deferra cancel dfr_01JFX3K9Q8T4C2M7ZP6R5W1N0B

API (for your apps): POST http://%s/v1/jobs  with header Authorization: Bearer <token>
  {"url":"https://example.com/hook","method":"POST","run_at":"2026-12-21T10:00:00+05:00","payload":{"order":42}}
Full API reference: README.md in the repository (README.ru.md in Russian).
`

// Main runs the CLI and returns the exit code.
func Main(version string, args []string) int {
	cfgPath := os.Getenv("DEFERRA_CONFIG")
	if cfgPath == "" {
		cfgPath = config.DefaultPath
	}
	// pull out global --config anywhere in args
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--config" || a == "-config":
			if i+1 < len(args) {
				cfgPath = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--config="):
			cfgPath = strings.TrimPrefix(a, "--config=")
		default:
			rest = append(rest, a)
		}
	}
	args = rest
	if len(args) == 0 {
		printHelp(version, cfgPath)
		return 0
	}
	cmd, args := args[0], args[1:]
	app := &app{version: version, cfgPath: cfgPath, out: os.Stdout}
	var err error
	switch cmd {
	case "help", "-h", "--help", "-help":
		printHelp(version, cfgPath)
	case "version", "-v", "--version":
		fmt.Println("deferra", version)
	case "serve":
		err = app.serve(args)
	case "status":
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			err = app.get(args)
		} else {
			err = app.status(args)
		}
	case "ports", "port":
		err = app.ports()
	case "start", "stop", "restart", "reload":
		if cmd == "reload" {
			cmd = "restart"
		}
		err = app.systemctl(cmd)
	case "logs", "log":
		err = app.logs(args)
	case "config":
		err = app.showConfig()
	case "check":
		err = app.check()
	case "token":
		err = app.token()
	case "count":
		err = app.count(args)
	case "list", "ls":
		err = app.list(args)
	case "get", "show", "job":
		err = app.get(args)
	case "add", "create", "schedule":
		err = app.add(args)
	case "edit", "update", "reschedule":
		err = app.edit(args)
	case "cancel", "delete", "rm":
		err = app.simple(args, "cancel")
	case "run", "trigger":
		err = app.simple(args, "run")
	default:
		fmt.Fprintf(os.Stderr, "deferra: unknown command %q. Run: deferra --help\n", cmd)
		return 2
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(os.Stderr, "deferra:", err)
		return 1
	}
	return 0
}

func printHelp(version, cfgPath string) {
	listen := "127.0.0.1:7979"
	if c, err := config.Load(cfgPath); err == nil {
		listen = c.Listen
	}
	fmt.Printf(helpText, version, config.DefaultPath, listen)
}

type app struct {
	version string
	cfgPath string
	cfg     *config.Config
	out     io.Writer
}

func (a *app) config() (*config.Config, error) {
	if a.cfg == nil {
		c, err := loadConfig(a.cfgPath)
		if err != nil {
			return nil, err
		}
		a.cfg = c
	}
	return a.cfg, nil
}

func (a *app) client() (*client, error) {
	c, err := a.config()
	if err != nil {
		return nil, err
	}
	return newClient(c), nil
}

// parse parses flags that may come before or after positional arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, fmt.Errorf("see: deferra --help")
			}
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// ---------- serve ----------

func (a *app) serve(args []string) error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	level := slog.LevelInfo
	if cfg.LogLevel == "debug" {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	if cfg.Token == "" {
		log.Warn("no token set in config: any local process can use the API")
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sch := scheduler.New(cfg, st, log, a.version)
	srv := api.New(cfg, sch, log, a.version)
	errc := make(chan error, 1)
	go func() {
		if err := srv.Serve(ctx); err != nil {
			errc <- err
			stop()
		}
	}()
	log.Info("deferra started", "version", a.version, "listen", cfg.Listen, "data", st.Path(), "workers", cfg.Workers)
	if err := sch.Start(ctx); err != nil {
		return err
	}
	select {
	case err := <-errc:
		return fmt.Errorf("api: %w", err)
	default:
	}
	log.Info("deferra stopped")
	return nil
}

// ---------- service ----------

type statsResp struct {
	Version   string         `json:"version"`
	PID       int            `json:"pid"`
	Listen    string         `json:"listen"`
	Port      string         `json:"port"`
	StartedAt time.Time      `json:"started_at"`
	Uptime    int64          `json:"uptime_seconds"`
	Timezone  string         `json:"timezone"`
	Workers   int            `json:"workers"`
	DataDir   string         `json:"data_dir"`
	DBBytes   int64          `json:"db_bytes"`
	Jobs      map[string]int `json:"jobs"`
	Total     int            `json:"jobs_total"`
	Pending   int            `json:"pending"`
	Delivered int64          `json:"delivered"`
	Errors    int64          `json:"errors"`
}

func serviceState() string {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return "no systemd"
	}
	out, _ := exec.Command("systemctl", "is-active", ServiceName).Output()
	s := strings.TrimSpace(string(out))
	if s == "" {
		s = "unknown"
	}
	en, _ := exec.Command("systemctl", "is-enabled", ServiceName).Output()
	if e := strings.TrimSpace(string(en)); e != "" {
		s += ", " + e
	}
	return s
}

func (a *app) status(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	var raw json.RawMessage
	apiErr := c.do("GET", "/v1/stats", nil, &raw)
	if *asJSON {
		if apiErr != nil {
			return apiErr
		}
		fmt.Fprintln(a.out, string(raw))
		return nil
	}
	w := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "Service:\t%s (systemd: %s)\n", ServiceName, serviceState())
	fmt.Fprintf(w, "CLI version:\t%s\n", a.version)
	fmt.Fprintf(w, "Config:\t%s\n", a.cfgPath)
	if apiErr != nil {
		fmt.Fprintf(w, "API:\tDOWN at %s\n", a.cfg.Listen)
		w.Flush()
		return fmt.Errorf("%v\nStart it: sudo deferra start   Log: sudo deferra logs -n 50", apiErr)
	}
	var s statsResp
	_ = json.Unmarshal(raw, &s)
	fmt.Fprintf(w, "API:\tUP  http://%s  (port %s, localhost only)\n", s.Listen, s.Port)
	fmt.Fprintf(w, "Server version:\t%s  pid %d\n", s.Version, s.PID)
	fmt.Fprintf(w, "Uptime:\t%s (since %s)\n", humanDur(time.Duration(s.Uptime)*time.Second), s.StartedAt.In(a.cfg.Loc).Format("2006-01-02 15:04:05 MST"))
	fmt.Fprintf(w, "Timezone:\t%s\n", s.Timezone)
	fmt.Fprintf(w, "Data:\t%s (%s)\n", s.DataDir, humanBytes(s.DBBytes))
	fmt.Fprintf(w, "Workers:\t%d\n", s.Workers)
	fmt.Fprintf(w, "Jobs pending:\t%d (scheduled %d, retrying %d, running %d)\n", s.Pending, s.Jobs["scheduled"], s.Jobs["retrying"], s.Jobs["running"])
	fmt.Fprintf(w, "Jobs finished:\tdone %d, failed %d, cancelled %d (kept %s)\n", s.Jobs["done"], s.Jobs["failed"], s.Jobs["cancelled"], humanDur(a.cfg.Retention))
	fmt.Fprintf(w, "Since start:\t%d delivered, %d errors\n", s.Delivered, s.Errors)
	if s.Version != a.version {
		fmt.Fprintf(w, "Note:\trunning server is %s, CLI is %s — run: sudo deferra restart\n", s.Version, a.version)
	}
	return w.Flush()
}

func (a *app) ports() error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	state := "down"
	if err := newClient(cfg).do("GET", "/health", nil, nil); err == nil {
		state = "listening"
	}
	fmt.Fprintf(a.out, "API  tcp  %s  (port %s, localhost only)  %s\n", cfg.Listen, cfg.Port(), state)
	fmt.Fprintln(a.out, "Change it: listen = 127.0.0.1:<port> in", a.cfgPath, "then sudo deferra restart")
	return nil
}

func (a *app) systemctl(cmd string) error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemctl not found: run the service manually with: deferra serve")
	}
	c := exec.Command("systemctl", cmd, ServiceName)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		if os.Geteuid() != 0 {
			return fmt.Errorf("systemctl %s failed: try with sudo", cmd)
		}
		return fmt.Errorf("systemctl %s failed: %v (see: deferra logs -n 50)", cmd, err)
	}
	if cmd == "stop" {
		fmt.Fprintln(a.out, "Stopped. Scheduled jobs are kept and will run after: sudo deferra start")
		return nil
	}
	// wait for the API
	cfg, err := a.config()
	if err != nil {
		return nil
	}
	cl := newClient(cfg)
	for i := 0; i < 20; i++ {
		if cl.do("GET", "/health", nil, nil) == nil {
			fmt.Fprintf(a.out, "Deferra is up on %s\n", cfg.Listen)
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("service did not answer on %s; see: sudo deferra logs -n 50", cfg.Listen)
}

func (a *app) logs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	n := fs.Int("n", 100, "")
	follow := fs.Bool("f", false, "")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if _, err := exec.LookPath("journalctl"); err != nil {
		return errors.New("journalctl not found")
	}
	jargs := []string{"-u", ServiceName, "-n", strconv.Itoa(*n), "--no-pager", "-o", "cat"}
	if *follow {
		jargs = append(jargs, "-f")
	}
	c := exec.Command("journalctl", jargs...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c.Run()
}

func (a *app) showConfig() error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	pub := cfg.Public()
	keys := make([]string, 0, len(pub))
	for k := range pub {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	w := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "file\t%s\n", cfg.Path)
	for _, k := range keys {
		fmt.Fprintf(w, "%s\t%v\n", k, pub[k])
	}
	return w.Flush()
}

func (a *app) check() error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "OK: %s (listen %s, timezone %s)\n", cfg.Path, cfg.Listen, cfg.Loc)
	return nil
}

func (a *app) token() error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	if cfg.Token == "" {
		return errors.New("no token is set (token = ... in config)")
	}
	fmt.Fprintln(a.out, cfg.Token)
	return nil
}

// ---------- jobs ----------

func (a *app) count(args []string) error {
	fs := flag.NewFlagSet("count", flag.ContinueOnError)
	status := fs.String("status", "", "")
	asJSON := fs.Bool("json", false, "")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	var s statsResp
	if err := c.do("GET", "/v1/stats", nil, &s); err != nil {
		return err
	}
	if *status != "" {
		n, ok := s.Jobs[*status]
		if *status == "pending" {
			n, ok = s.Pending, true
		}
		if !ok {
			return fmt.Errorf("unknown status %q", *status)
		}
		fmt.Fprintln(a.out, n)
		return nil
	}
	if *asJSON {
		b, _ := json.Marshal(map[string]any{"total": s.Total, "pending": s.Pending, "by_status": s.Jobs})
		fmt.Fprintln(a.out, string(b))
		return nil
	}
	w := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "pending (will run)\t%d\n", s.Pending)
	for _, st := range job.AllStatuses {
		fmt.Fprintf(w, "  %s\t%d\n", st, s.Jobs[st])
	}
	fmt.Fprintf(w, "total\t%d\n", s.Total)
	return w.Flush()
}

type listResp struct {
	Jobs  []job.Job `json:"jobs"`
	Total int       `json:"total"`
}

func (a *app) list(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	status := fs.String("status", "", "")
	tag := fs.String("tag", "", "")
	limit := fs.Int("limit", 50, "")
	offset := fs.Int("offset", 0, "")
	asc := fs.Bool("asc", false, "")
	all := fs.Bool("all", false, "")
	asJSON := fs.Bool("json", false, "")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *all {
		*limit = 1000
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("limit", strconv.Itoa(*limit))
	q.Set("offset", strconv.Itoa(*offset))
	if *status != "" {
		q.Set("status", *status)
	}
	if *tag != "" {
		q.Set("tag", *tag)
	}
	if *asc {
		q.Set("order", "asc")
	}
	if *asJSON {
		var raw json.RawMessage
		if err := c.do("GET", "/v1/jobs?"+q.Encode(), nil, &raw); err != nil {
			return err
		}
		fmt.Fprintln(a.out, string(raw))
		return nil
	}
	var r listResp
	if err := c.do("GET", "/v1/jobs?"+q.Encode(), nil, &r); err != nil {
		return err
	}
	if len(r.Jobs) == 0 {
		fmt.Fprintln(a.out, "No jobs.")
		return nil
	}
	w := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSTATUS\tMETHOD\tRUN AT\tTRY\tCRON\tURL\tNAME")
	for _, j := range r.Jobs {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d/%d\t%s\t%s\t%s\n", j.ID, j.Status, j.Method,
			a.fmtTime(j.RunAt), j.Attempt, j.MaxAttempts, dash(j.Cron), trunc(j.URL, 50), trunc(j.Name, 30))
	}
	w.Flush()
	fmt.Fprintf(a.out, "Shown %d of %d.\n", len(r.Jobs), r.Total)
	return nil
}

func (a *app) get(args []string) error {
	fs := flag.NewFlagSet("get", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: deferra get <id> [--json]")
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	if *asJSON {
		var raw json.RawMessage
		if err := c.do("GET", "/v1/jobs/"+url.PathEscape(pos[0]), nil, &raw); err != nil {
			return err
		}
		fmt.Fprintln(a.out, string(raw))
		return nil
	}
	var r struct{ Job job.Job }
	if err := c.do("GET", "/v1/jobs/"+url.PathEscape(pos[0]), nil, &r); err != nil {
		return err
	}
	a.printJob(&r.Job)
	return nil
}

func (a *app) printJob(j *job.Job) {
	w := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "ID:\t%s\n", j.ID)
	fmt.Fprintf(w, "Status:\t%s\n", strings.ToUpper(j.Status))
	if j.Name != "" {
		fmt.Fprintf(w, "Name:\t%s\n", j.Name)
	}
	if j.Key != "" {
		fmt.Fprintf(w, "Key:\t%s\n", j.Key)
	}
	if len(j.Tags) > 0 {
		fmt.Fprintf(w, "Tags:\t%s\n", strings.Join(j.Tags, ", "))
	}
	fmt.Fprintf(w, "Target:\t%s %s\n", j.Method, j.URL)
	if job.Pending(j.Status) {
		fmt.Fprintf(w, "Next run:\t%s (%s)\n", a.fmtTime(j.RunAt), until(j.RunAt))
	} else {
		fmt.Fprintf(w, "Run at:\t%s\n", a.fmtTime(j.RunAt))
	}
	if j.Cron != "" {
		fmt.Fprintf(w, "Cron:\t%s (%s)\n", j.Cron, dash(j.Timezone))
		if j.Until != nil {
			fmt.Fprintf(w, "Until:\t%s\n", a.fmtTime(*j.Until))
		}
	}
	fmt.Fprintf(w, "Attempts:\t%d of %d (timeout %s, retry on 5xx: %v)\n", j.Attempt, j.MaxAttempts, time.Duration(j.Timeout), j.RetryOn5xx)
	fmt.Fprintf(w, "Runs done:\t%d\n", j.Runs)
	if j.LastStatus != 0 || j.LastError != "" {
		last := ""
		if j.LastStatus != 0 {
			last = "HTTP " + strconv.Itoa(j.LastStatus)
		}
		if j.LastError != "" {
			last = strings.TrimSpace(last + " " + j.LastError)
		}
		fmt.Fprintf(w, "Last result:\t%s\n", last)
	}
	fmt.Fprintf(w, "Created:\t%s\n", a.fmtTime(j.CreatedAt))
	fmt.Fprintf(w, "Updated:\t%s\n", a.fmtTime(j.UpdatedAt))
	if j.FinishedAt != nil {
		fmt.Fprintf(w, "Finished:\t%s\n", a.fmtTime(*j.FinishedAt))
	}
	for k, v := range j.Headers {
		fmt.Fprintf(w, "Header:\t%s: %s\n", k, v)
	}
	if len(j.Payload) > 0 {
		fmt.Fprintf(w, "Payload:\t%s\n", trunc(string(j.Payload), 300))
	}
	w.Flush()
	if len(j.History) > 0 {
		fmt.Fprintln(a.out, "\nHistory:")
		hw := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(hw, "  #\tSTARTED\tMS\tRESULT\tRESPONSE")
		for _, h := range j.History {
			res := "HTTP " + strconv.Itoa(h.StatusCode)
			if h.Error != "" {
				res = h.Error
			}
			fmt.Fprintf(hw, "  %d\t%s\t%d\t%s\t%s\n", h.N, a.fmtTime(h.StartedAt), h.DurationMs, trunc(res, 60),
				trunc(strings.Join(strings.Fields(h.Response), " "), 60))
		}
		hw.Flush()
	}
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

type jobFlags struct {
	fs                                               *flag.FlagSet
	url, method, at, in, cronE, tz, until, data, key *string
	name, timeout                                    *string
	attempts                                         *int
	retry5xx                                         *bool
	headers, tags                                    multi
	asJSON                                           *bool
}

func newJobFlags(name string) *jobFlags {
	f := &jobFlags{fs: flag.NewFlagSet(name, flag.ContinueOnError)}
	f.url = f.fs.String("url", "", "")
	f.method = f.fs.String("method", "", "")
	f.at = f.fs.String("at", "", "")
	f.in = f.fs.String("in", "", "")
	f.cronE = f.fs.String("cron", "", "")
	f.tz = f.fs.String("tz", "", "")
	f.until = f.fs.String("until", "", "")
	f.data = f.fs.String("data", "", "")
	f.key = f.fs.String("key", "", "")
	f.name = f.fs.String("name", "", "")
	f.timeout = f.fs.String("timeout", "", "")
	f.attempts = f.fs.Int("attempts", 0, "")
	f.retry5xx = f.fs.Bool("retry-5xx", false, "")
	f.asJSON = f.fs.Bool("json", false, "")
	f.fs.Var(&f.headers, "header", "")
	f.fs.Var(&f.tags, "tag", "")
	return f
}

// spec builds a request body with only the flags that were set.
func (f *jobFlags) spec() (map[string]any, error) {
	set := map[string]bool{}
	f.fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	m := map[string]any{}
	str := func(flagName, key string, v *string) {
		if set[flagName] {
			m[key] = *v
		}
	}
	str("url", "url", f.url)
	str("method", "method", f.method)
	str("at", "run_at", f.at)
	str("in", "delay", f.in)
	str("cron", "cron", f.cronE)
	str("tz", "timezone", f.tz)
	str("until", "until", f.until)
	str("key", "key", f.key)
	str("name", "name", f.name)
	str("timeout", "timeout", f.timeout)
	if set["attempts"] {
		m["max_attempts"] = *f.attempts
	}
	if set["retry-5xx"] {
		m["retry_on_5xx"] = *f.retry5xx
	}
	if set["data"] {
		d := *f.data
		if strings.HasPrefix(d, "@") {
			b, err := os.ReadFile(d[1:])
			if err != nil {
				return nil, err
			}
			d = string(b)
		}
		if !json.Valid([]byte(d)) {
			return nil, errors.New("--data must be valid JSON, e.g. '{\"order\":42}'")
		}
		m["payload"] = json.RawMessage(d)
	}
	if len(f.headers) > 0 {
		h := map[string]string{}
		for _, kv := range f.headers {
			k, v, ok := strings.Cut(kv, ":")
			if !ok {
				return nil, fmt.Errorf("--header %q: use \"Name: value\"", kv)
			}
			h[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
		m["headers"] = h
	}
	if len(f.tags) > 0 {
		m["tags"] = []string(f.tags)
	}
	return m, nil
}

func (a *app) add(args []string) error {
	f := newJobFlags("add")
	pos, err := parse(f.fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("unexpected argument %q (use --url ...)", pos[0])
	}
	body, err := f.spec()
	if err != nil {
		return err
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	var r struct {
		Job       job.Job `json:"job"`
		Duplicate bool    `json:"duplicate"`
	}
	if err := c.do("POST", "/v1/jobs", body, &r); err != nil {
		return err
	}
	if *f.asJSON {
		b, _ := json.Marshal(r)
		fmt.Fprintln(a.out, string(b))
		return nil
	}
	if r.Duplicate {
		fmt.Fprintf(a.out, "A job with key %q already exists: %s (%s)\n", r.Job.Key, r.Job.ID, r.Job.Status)
		return nil
	}
	fmt.Fprintf(a.out, "Scheduled %s: %s %s at %s (%s)\n", r.Job.ID, r.Job.Method, r.Job.URL, a.fmtTime(r.Job.RunAt), until(r.Job.RunAt))
	return nil
}

func (a *app) edit(args []string) error {
	f := newJobFlags("edit")
	pos, err := parse(f.fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: deferra edit <id> [--url ...] [--at ...|--in ...] [--data ...]")
	}
	body, err := f.spec()
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return errors.New("nothing to change: pass at least one flag, e.g. --at \"2026-12-25 12:00\"")
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	var r struct{ Job job.Job }
	if err := c.do("PATCH", "/v1/jobs/"+url.PathEscape(pos[0]), body, &r); err != nil {
		return err
	}
	fmt.Fprintln(a.out, "Updated.")
	a.printJob(&r.Job)
	return nil
}

func (a *app) simple(args []string, op string) error {
	fs := flag.NewFlagSet(op, flag.ContinueOnError)
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return fmt.Errorf("usage: deferra %s <id> [<id>...]", op)
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	failed := 0
	for _, id := range pos {
		var r struct{ Job job.Job }
		var e error
		if op == "cancel" {
			e = c.do("DELETE", "/v1/jobs/"+url.PathEscape(id), nil, &r)
		} else {
			e = c.do("POST", "/v1/jobs/"+url.PathEscape(id)+"/run", nil, &r)
		}
		if e != nil {
			failed++
			fmt.Fprintf(os.Stderr, "%s: %v\n", id, e)
			continue
		}
		if op == "cancel" {
			fmt.Fprintf(a.out, "Cancelled %s\n", id)
		} else {
			fmt.Fprintf(a.out, "Queued %s to run now\n", id)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d failed", failed, len(pos))
	}
	return nil
}

// ---------- helpers ----------

func (a *app) fmtTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	loc := time.Local
	if a.cfg != nil && a.cfg.Loc != nil {
		loc = a.cfg.Loc
	}
	return t.In(loc).Format("2006-01-02 15:04:05")
}

func until(t time.Time) string {
	d := time.Until(t).Round(time.Second)
	if d <= 0 {
		return "now"
	}
	return "in " + humanDur(d)
}

func humanDur(d time.Duration) string {
	if d >= 48*time.Hour {
		days := d / (24 * time.Hour)
		h := (d % (24 * time.Hour)) / time.Hour
		if h == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd%dh", days, h)
	}
	if d >= time.Hour {
		return (d / time.Minute * time.Minute).String()
	}
	return d.String()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
