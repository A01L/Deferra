// Package api is the local HTTP API (JSON) used by applications and by the CLI.
package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/A01L/Deferra/internal/config"
	"github.com/A01L/Deferra/internal/job"
	"github.com/A01L/Deferra/internal/scheduler"
	"github.com/A01L/Deferra/internal/store"
)

// Server serves the API.
type Server struct {
	cfg     *config.Config
	sch     *scheduler.Scheduler
	log     *slog.Logger
	version string
}

// New creates the API server.
func New(cfg *config.Config, sch *scheduler.Scheduler, log *slog.Logger, version string) *Server {
	return &Server{cfg: cfg, sch: sch, log: log, version: version}
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /v1/stats", s.auth(s.stats))
	mux.HandleFunc("POST /v1/jobs", s.auth(s.create))
	mux.HandleFunc("GET /v1/jobs", s.auth(s.list))
	mux.HandleFunc("GET /v1/jobs/{id}", s.auth(s.get))
	mux.HandleFunc("PATCH /v1/jobs/{id}", s.auth(s.edit))
	mux.HandleFunc("PUT /v1/jobs/{id}", s.auth(s.edit))
	mux.HandleFunc("DELETE /v1/jobs/{id}", s.auth(s.cancel))
	mux.HandleFunc("POST /v1/jobs/{id}/cancel", s.auth(s.cancel))
	mux.HandleFunc("POST /v1/jobs/{id}/run", s.auth(s.runNow))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotFound, "not found: see https://github.com/A01L/Deferra#api")
	})
	return localOnly(mux)
}

// Serve listens on cfg.Listen until ctx is done.
func (s *Server) Serve(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	s.log.Info("api listening", "addr", ln.Addr().String())
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// localOnly refuses any client that is not on the loopback interface.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || !ip.IsLoopback() {
			writeErr(w, http.StatusForbidden, "deferra accepts requests from localhost only")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Token != "" {
			got := r.Header.Get("X-Deferra-Token")
			if a := r.Header.Get("Authorization"); got == "" && len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
				got = strings.TrimSpace(a[7:])
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.Token)) != 1 {
				writeErr(w, http.StatusUnauthorized, "missing or wrong token (header Authorization: Bearer <token>)")
				return
			}
		}
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	var ve *job.ValidationError
	var ce *scheduler.ConflictError
	switch {
	case errors.As(err, &ve):
		writeErr(w, http.StatusBadRequest, ve.Msg)
	case errors.As(err, &ce):
		writeErr(w, http.StatusConflict, ce.Msg)
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "job not found")
	default:
		s.log.Error("api", "err", err)
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) readSpec(w http.ResponseWriter, r *http.Request) (*job.Spec, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, s.cfg.MaxPayloadBytes+64<<10))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "cannot read body")
		return nil, false
	}
	var spec job.Spec
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return nil, false
	}
	return &spec, true
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": s.version})
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	counts, err := s.sch.Store().Counts()
	if err != nil {
		s.fail(w, err)
		return
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	st, _ := os.Stat(s.sch.Store().Path())
	var dbSize int64
	if st != nil {
		dbSize = st.Size()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":        s.version,
		"pid":            os.Getpid(),
		"listen":         s.cfg.Listen,
		"port":           s.cfg.Port(),
		"started_at":     s.sch.Started().UTC(),
		"uptime_seconds": int64(time.Since(s.sch.Started()).Seconds()),
		"timezone":       s.cfg.Loc.String(),
		"workers":        s.cfg.Workers,
		"data_dir":       s.cfg.DataDir,
		"db_bytes":       dbSize,
		"jobs":           counts,
		"jobs_total":     total,
		"pending":        counts[job.StatusScheduled] + counts[job.StatusRetrying],
		"in_queue":       s.sch.Planned(),
		"delivered":      s.sch.Delivered.Load(),
		"errors":         s.sch.Errors.Load(),
		"config":         s.cfg.Public(),
	})
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	spec, ok := s.readSpec(w, r)
	if !ok {
		return
	}
	j, dup, err := s.sch.Create(spec)
	if err != nil {
		s.fail(w, err)
		return
	}
	code := http.StatusCreated
	if dup {
		code = http.StatusOK
	}
	writeJSON(w, code, map[string]any{"job": j, "duplicate": dup})
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.Filter{Status: q.Get("status"), Tag: q.Get("tag"), Oldest: q.Get("order") == "asc"}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	f.Offset, _ = strconv.Atoi(q.Get("offset"))
	if f.Limit > 1000 {
		f.Limit = 1000
	}
	jobs, total, err := s.sch.Store().List(f)
	if err != nil {
		s.fail(w, err)
		return
	}
	if q.Get("full") != "1" {
		for _, j := range jobs {
			j.History = nil
		}
	}
	if jobs == nil {
		jobs = []*job.Job{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs, "total": total})
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	j, err := s.sch.Get(r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": j})
}

func (s *Server) edit(w http.ResponseWriter, r *http.Request) {
	spec, ok := s.readSpec(w, r)
	if !ok {
		return
	}
	j, err := s.sch.Edit(r.PathValue("id"), spec)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": j})
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	j, err := s.sch.Cancel(r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": j})
}

func (s *Server) runNow(w http.ResponseWriter, r *http.Request) {
	j, err := s.sch.RunNow(r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": j})
}
