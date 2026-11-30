// Package server wires storage, the query engine and the HTTP API into a
// running TinyObs server.
package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/nicktill/tinyobs/pkg/api"
	"github.com/nicktill/tinyobs/pkg/config"
	"github.com/nicktill/tinyobs/pkg/promql"
	"github.com/nicktill/tinyobs/pkg/rules"
	"github.com/nicktill/tinyobs/pkg/scrape"
	"github.com/nicktill/tinyobs/pkg/tsdb"
	"github.com/nicktill/tinyobs/web"
)

// Version is the TinyObs version, set at build time with -ldflags.
var Version = "2.0.0"

// Config configures a Server.
type Config struct {
	Listen    string // address to listen on, e.g. "127.0.0.1:8080"
	DataDir   string
	Retention time.Duration
	MaxSeries int
	// MaxSeriesPerMetric caps series per metric name; see tsdb.Options.
	MaxSeriesPerMetric int
	MemoryMB           int64
	// WebDir serves the dashboard from disk instead of the copy compiled
	// into the binary, so edits show up on reload. For UI development.
	WebDir string
	// File is the parsed configuration file: scrape targets, rule files and
	// Alertmanagers. Nil means none of them.
	File *config.Config
	// AuthToken, when set, is required as "Authorization: Bearer <token>"
	// on the write endpoints. Reads stay open so the dashboard and Grafana
	// work unchanged; bind to localhost or a private network to protect them.
	AuthToken string
	Logger    *slog.Logger
}

// Server is a running TinyObs instance.
type Server struct {
	cfg    Config
	log    *slog.Logger
	db     *tsdb.DB
	engine *promql.Engine
	scrape *scrape.Manager
	rules  *rules.Manager
	http   *http.Server

	httpMetrics *httpMetrics
	retention   retentionStats
}

// New opens storage and builds the HTTP handlers.
func New(cfg Config) (*Server, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	db, err := tsdb.Open(tsdb.Options{
		Dir:                cfg.DataDir,
		Retention:          cfg.Retention,
		MaxSeries:          cfg.MaxSeries,
		MaxSeriesPerMetric: cfg.MaxSeriesPerMetric,
		MemoryMB:           cfg.MemoryMB,
	})
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:         cfg,
		log:         cfg.Logger,
		db:          db,
		engine:      promql.NewEngine(db, promql.EngineOptions{}),
		httpMetrics: newHTTPMetrics(),
	}
	if f := cfg.File; f != nil {
		s.scrape = scrape.NewManager(db, f, "TinyObs/"+Version, cfg.Logger)
		groups, err := rules.LoadFiles(f.RuleFiles, time.Duration(f.Global.EvaluationInterval))
		if err != nil {
			db.Close()
			return nil, err
		}
		s.rules = rules.NewManager(db, s.engine, groups, rules.NewNotifier(f.Alerting, cfg.Logger), cfg.Logger)
	}
	s.http = &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		// Range queries can legitimately take a while; the engine has its own timeout.
		WriteTimeout: 2 * time.Minute,
	}
	return s, nil
}

// DB returns the server's storage. For tests and embedding.
func (s *Server) DB() *tsdb.DB { return s.db }

// Handler returns the server's HTTP handler. For tests.
func (s *Server) Handler() http.Handler { return s.http.Handler }

// Rules returns the state of every rule group.
func (s *Server) Rules() []rules.GroupStatus {
	if s.rules == nil {
		return nil
	}
	return s.rules.Status()
}

// Targets returns the state of every scrape target.
func (s *Server) Targets() []scrape.TargetStatus {
	if s.scrape == nil {
		return nil
	}
	return s.scrape.Targets()
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	(&api.API{DB: s.db, Engine: s.engine, BuildInfo: api.BuildInfo{Version: Version}, Auth: s.requireToken, Targets: s.Targets, Rules: s.Rules}).Register(mux)
	mux.HandleFunc("GET /-/healthy", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "TinyObs is Healthy.")
	})
	mux.HandleFunc("GET /-/ready", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "TinyObs is Ready.")
	})
	mux.HandleFunc("GET /metrics", s.selfMetrics)
	mux.HandleFunc("POST /v1/ingest", s.requireToken(s.ingest))
	var files fs.FS = web.FS
	if s.cfg.WebDir != "" {
		files = os.DirFS(s.cfg.WebDir)
	}
	mux.Handle("GET /web/", http.StripPrefix("/web/", http.FileServerFS(files)))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, files, "dashboard.html")
	})
	return s.httpMetrics.wrap(mux)
}

// requireToken wraps a write handler with the bearer token check, when a
// token is configured.
func (s *Server) requireToken(h http.HandlerFunc) http.HandlerFunc {
	if s.cfg.AuthToken == "" {
		return h
	}
	want := []byte("Bearer " + s.cfg.AuthToken)
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="tinyobs"`)
			http.Error(w, "missing or invalid bearer token", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

// Run serves HTTP and runs background work until ctx is cancelled, then shuts
// down gracefully: in-flight requests finish and storage is closed.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		s.db.Close()
		return err
	}
	s.log.Info("listening", "addr", ln.Addr().String())

	var wg sync.WaitGroup
	bg, stopBG := context.WithCancel(context.Background())
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.retentionLoop(bg)
	}()
	if s.scrape != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.scrape.Run(bg)
		}()
		for _, t := range s.scrape.Targets() {
			s.log.Info("scraping", "job", t.Job, "url", t.URL, "interval", t.ScrapeInterval)
		}
	}
	if s.rules != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.rules.Run(bg)
		}()
		for _, g := range s.rules.Status() {
			s.log.Info("evaluating rules", "group", g.Name, "file", g.File, "rules", len(g.Rules), "interval", g.Interval)
		}
	}

	errc := make(chan error, 1)
	go func() { errc <- s.http.Serve(ln) }()

	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	// Stop scraping and rule evaluation before the HTTP server, so a target
	// that is TinyObs itself isn't recorded as down on the way out.
	stopBG()
	wg.Wait()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if serr := s.http.Shutdown(shutdownCtx); serr != nil {
		s.log.Warn("http shutdown", "err", serr)
	}
	if cerr := s.db.Close(); cerr != nil {
		s.log.Error("closing storage", "err", cerr)
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// retentionLoop applies retention at startup and then hourly.
func (s *Server) retentionLoop(ctx context.Context) {
	apply := func() {
		start := time.Now()
		err := s.db.ApplyRetention()
		s.retention.record(time.Since(start), err)
		if err != nil {
			s.log.Error("retention failed", "err", err)
			return
		}
		s.log.Debug("retention applied", "took", time.Since(start).Round(time.Millisecond))
	}
	apply()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			apply()
		}
	}
}
