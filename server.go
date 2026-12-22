package main

// Service mode (the default, like vx-3-report): a Gin HTTP server so cron can
// start the weekly run with a URL, the way vx-report is triggered. One run at a
// time per process.
//
//	GET  /api/v1/health        {"status":"healthy"} (no key)
//	POST /api/v1/links/run     start a run in the background; 202, or 409 while one is running
//	GET  /api/v1/links/status  the current or last run
//	POST /api/v1/links/stop    cancel the running run (progress is written, the next run resumes)
//
// Every endpoint except /health needs the header X-Link-Cron-Key = LINKGEN_CRON_KEY.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	defaultListenAddr = "127.0.0.1:8095"
	cronKeyHeader     = "X-Link-Cron-Key"
	shutdownTimeout   = 10 * time.Second
	maxRunBody        = 4 << 10
)

// runFunc runs one full run; runOnce in production, a stub in tests.
type runFunc func(ctx context.Context, runID string, o runOpts) runResult

// runState is what GET /status reports.
type runState struct {
	RunID      string     `json:"run_id"`
	State      string     `json:"state"` // running | done | failed | stopped
	Opts       runOpts    `json:"opts"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Result     *runResult `json:"result,omitempty"`
}

type server struct {
	key   []byte
	base  context.Context // a run's ctx derives from it, so shutdown stops the run
	runFn runFunc

	mu     sync.Mutex
	cur    *runState // the running or the last run; nil before the first
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newServer(base context.Context, key string, fn runFunc) *server {
	return &server{key: []byte(key), base: base, runFn: fn}
}

// serve runs the HTTP service until ctx is cancelled (SIGTERM / Ctrl-C), then
// stops accepting requests, cancels the running run and waits for it to finish.
func serve(ctx context.Context) error {
	key := strings.TrimSpace(os.Getenv("LINKGEN_CRON_KEY"))
	if key == "" {
		return errors.New("LINKGEN_CRON_KEY is empty: the service refuses to expose /run without a key (use --once for a single run)")
	}
	addr := strings.TrimSpace(os.Getenv("LINKGEN_ADDR"))
	if addr == "" {
		addr = defaultListenAddr
	}
	s := newServer(ctx, key, runOnce)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	hs := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()
	logf("INFO", "serve listening addr=%s", addr)

	select {
	case err := <-errc:
		s.shutdownRun()
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}
	logf("INFO", "serve shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		logf("WARN", "http shutdown: %v", err)
	}
	s.shutdownRun()
	logf("INFO", "serve stopped")
	return nil
}

// shutdownRun cancels the running run, if any, and waits for it to return.
func (s *server) shutdownRun() {
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *server) handler() http.Handler {
	if os.Getenv("GIN_MODE") == "" {
		gin.SetMode(gin.ReleaseMode)
	}
	router := gin.Default()
	api := router.Group("/api/v1")
	api.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "healthy"})
	})
	links := api.Group("/links", s.auth)
	links.POST("/run", s.handleRun)
	links.GET("/status", s.handleStatus)
	links.POST("/stop", s.handleStop)
	return router
}

func (s *server) auth(c *gin.Context) {
	got := []byte(c.GetHeader(cronKeyHeader))
	if len(s.key) == 0 || subtle.ConstantTimeCompare(got, s.key) != 1 {
		logf("WARN", "http %s %s rejected: missing or wrong %s remote=%s", c.Request.Method, c.Request.URL.Path, cronKeyHeader, c.ClientIP())
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"status": "failed", "error": "missing or wrong " + cronKeyHeader})
		return
	}
	c.Next()
}

func (s *server) handleRun(c *gin.Context) {
	o, err := parseRunOpts(c.Request)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "failed", "error": "Invalid request parameters: " + err.Error()})
		return
	}
	st, started := s.start(o)
	if !started {
		c.JSON(http.StatusConflict, gin.H{"status": "running", "run_id": st.RunID})
		return
	}
	logf("INFO", "http POST /run started run_id=%s opts=%+v", st.RunID, o)
	c.JSON(http.StatusAccepted, gin.H{"status": "started", "run_id": st.RunID})
}

func (s *server) handleStatus(c *gin.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil {
		c.JSON(http.StatusOK, gin.H{"state": "idle"})
		return
	}
	c.JSON(http.StatusOK, s.cur)
}

func (s *server) handleStop(c *gin.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil || s.cur.State != "running" {
		c.JSON(http.StatusConflict, gin.H{"status": "idle"})
		return
	}
	s.cancel()
	logf("INFO", "http POST /stop run_id=%s", s.cur.RunID)
	c.JSON(http.StatusAccepted, gin.H{"status": "stopping", "run_id": s.cur.RunID})
}

// start launches a run unless one is running. It returns the running or the new
// run's state and whether it started one.
func (s *server) start(o runOpts) (runState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil && s.cur.State == "running" {
		return *s.cur, false
	}
	if s.base.Err() != nil {
		return runState{State: "stopped"}, false
	}
	now := time.Now()
	st := &runState{RunID: fmt.Sprintf("linkgen-%d", now.Unix()), State: "running", Opts: o, StartedAt: now}
	ctx, cancel := context.WithCancel(s.base)
	s.cur, s.cancel = st, cancel
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		res := s.call(ctx, st.RunID, o)
		end := time.Now()
		s.mu.Lock()
		defer s.mu.Unlock()
		st.FinishedAt, st.Result = &end, &res
		switch {
		case ctx.Err() != nil:
			st.State = "stopped"
		case res.Code == 2:
			st.State = "failed"
		default:
			st.State = "done"
		}
		logf("INFO", "run finished run_id=%s state=%s exit_code=%d dur=%s", st.RunID, st.State, res.Code, end.Sub(st.StartedAt).Round(time.Millisecond))
	}()
	return *st, true
}

// call runs fn, turning a panic into a failed result so the service keeps serving.
func (s *server) call(ctx context.Context, runID string, o runOpts) (res runResult) {
	defer func() {
		if r := recover(); r != nil {
			res = failRun("run panicked: %v", r)
		}
	}()
	return s.runFn(ctx, runID, o)
}

// parseRunOpts reads the CLI-equivalent switches from an optional JSON body and
// then the query string (the query wins). Anything absent keeps the CLI default.
func parseRunOpts(r *http.Request) (runOpts, error) {
	o := defaultRunOpts()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRunBody+1))
	if err != nil {
		return o, fmt.Errorf("read body: %w", err)
	}
	if len(body) > maxRunBody {
		return o, errors.New("body too large")
	}
	if strings.TrimSpace(string(body)) != "" {
		dec := json.NewDecoder(strings.NewReader(string(body)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&o); err != nil {
			return o, fmt.Errorf("invalid JSON body: %w", err)
		}
	}
	q := r.URL.Query()
	for name, dst := range map[string]*bool{
		"dry_run": &o.DryRun, "refresh_asins": &o.RefreshASINs, "refresh_affiliates": &o.RefreshAffiliates,
		"create_links": &o.CreateLinks, "recompute": &o.Recompute,
	} {
		if v := q.Get(name); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return o, fmt.Errorf("%s: want true or false, got %q", name, v)
			}
			*dst = b
		}
	}
	if v := q.Get("as_of"); v != "" {
		o.AsOf = v
	}
	if o.AsOf != "" {
		if _, err := parseAsOf(o.AsOf, time.Now()); err != nil {
			return o, err
		}
	}
	return o, nil
}
