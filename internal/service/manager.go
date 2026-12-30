package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/orpheus-agents/orpheus-mattermost/internal/transcription"
	"github.com/orpheus-agents/orpheus/agentcontract"

	"github.com/orpheus-agents/orpheus-mattermost/internal/agentbox"
	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
)

type connection struct {
	runtime *Runtime
	reload  chan config.Config
}

// Manager shares one HTTP listener across independent Mattermost connections.
// Workflows using the same URL/token reference share routing and one event stream.
type Manager struct {
	Config      config.Config
	API         API
	Reload      <-chan config.Config
	Logger      *slog.Logger
	connections map[config.Endpoint]connection
}

func (m *Manager) Init(ctx context.Context) error {
	if m.Logger == nil {
		m.Logger = slog.Default()
	}
	m.connections = map[config.Endpoint]connection{}
	bots := map[string]bool{}
	for endpoint, cfg := range m.Config.Groups() {
		token, err := config.Secret(endpoint.TokenEnv)
		if err != nil {
			return err
		}
		mm := mattermost.New(endpoint.BaseURL, token, cfg.HTTPTimeout.Value())
		engine := &Engine{Config: cfg, MM: mm, API: m.API, logger: m.Logger, Replies: loadReplyAuthority()}
		if cfg.Transcription.URL != "" {
			raw, err := os.ReadFile(os.Getenv("TRANSCRIPTION_API_KEY_FILE"))
			if err != nil || len(raw) > 4096 {
				return errors.New("transcription credential file unavailable")
			}
			key := strings.TrimSpace(string(raw))
			if key == "" || strings.ContainsAny(key, "\r\n\x00") {
				return errors.New("invalid transcription credential")
			}
			engine.Voice = transcription.New(cfg.Transcription.URL, cfg.Transcription.Model, key, cfg.Transcription.Timeout)
		}

		if os.Getenv("AGENTBOX_API_KEY") != "" {
			sandbox, err := agentbox.New(cfg, m.API, mm, m.Logger)
			if err != nil {
				return err
			}
			engine.Sandbox = sandbox
		}
		if err := engine.Validate(ctx); err != nil {
			return err
		}
		if bots[engine.SourceID] {
			return errors.New("workflows for the same Mattermost bot must share one token_env reference")
		}
		bots[engine.SourceID] = true
		reload := make(chan config.Config, 1)
		m.connections[endpoint] = connection{runtime: &Runtime{Engine: engine, Reload: reload, Logger: m.Logger}, reload: reload}
	}
	return m.startup(ctx)
}
func (m *Manager) Handler() http.Handler {
	mux := http.NewServeMux()
	registerSchedules(mux, m.Logger, func(source string) *Runtime {
		for _, c := range m.connections {
			if c.runtime.Engine.SourceID == source {
				return c.runtime
			}
		}
		return nil
	})
	mux.HandleFunc("GET /mattermost-report/v1/jobs/{job}/{action}", m.reportHTTP)
	mux.HandleFunc("POST /mattermost-report/v1/jobs/{job}/{action}", m.reportHTTP)
	lookup := func(report bool) func(context.Context, agentcontract.Assignment) error {
		return func(ctx context.Context, a agentcontract.Assignment) error {
			for _, c := range m.connections {
				e := c.runtime.Engine
				if e.SourceID == a.Delivery.Source {
					if report {
						return e.confirmReportStage(ctx, a)
					}
					return e.confirmExternal(ctx, a)
				}
			}
			return errors.New("unknown connector")
		}
	}
	mux.Handle("POST /internal/audience/confirm", withPublishedDraft(audienceConfirmationHandler(m.Logger, lookup(false), lookup(true)), func(source string) *Engine {
		for _, c := range m.connections {
			if c.runtime.Engine.SourceID == source {
				return c.runtime.Engine
			}
		}
		return nil
	}))
	health := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	ready := func(w http.ResponseWriter, _ *http.Request) {
		for _, c := range m.connections {
			if !c.runtime.ready.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	}
	mux.HandleFunc("GET /health", health)
	mux.HandleFunc("GET /healthz", health)
	mux.HandleFunc("GET /ready", ready)
	mux.HandleFunc("GET /readyz", ready)
	sources := make([]metricSource, 0, len(m.connections))
	for _, c := range m.connections {
		sources = append(sources, metricSource{runtime: c.runtime, source: c.runtime.Engine.SourceID})
	}
	mux.Handle("GET /metrics", metricsHandler(sources, true))
	return mux
}
func (m *Manager) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	done := make(chan error, len(m.connections))
	for _, connection := range m.connections {
		wg.Go(func() { done <- connection.runtime.Run(ctx) })
	}
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-done:
			cancel()
			return err
		case cfg := <-m.Reload:
			if err := m.reload(cfg); err != nil {
				m.Logger.Error("configuration reload rejected", "reason", err.Error())
			}
		}
	}
}
func (m *Manager) reload(cfg config.Config) error {
	if !reloadCompatible(m.Config, cfg) {
		return errors.New("process settings require restart")
	}
	groups := cfg.Groups()
	for endpoint := range groups {
		if _, ok := m.connections[endpoint]; !ok {
			return errors.New("new Mattermost connections require restart")
		}
	}
	for _, c := range m.connections {
		if len(c.reload) != 0 {
			return errors.New("configuration reload already pending")
		}
	}
	for endpoint, c := range m.connections {
		group, ok := groups[endpoint]
		if !ok {
			group = cfg
			group.Workflows = nil
		}
		c.reload <- group
	}
	m.Config = cfg
	return nil
}
