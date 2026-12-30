package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/orpheus-agents/orpheus-mattermost/internal/config"
	"github.com/orpheus-agents/orpheus-mattermost/internal/mattermost"
	"github.com/orpheus-agents/orpheus-mattermost/internal/orpheus"
	"github.com/orpheus-agents/orpheus-mattermost/internal/service"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("command failed", "error", err.Error())
		os.Exit(1)
	}
}
func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: orpheus-mattermost serve|validate|healthcheck|export-checkpoint|list-channel-admission-bindings|check-channel-admission|check-accepted-file")
	}
	if args[0] == "check-accepted-file" {
		return checkAcceptedFile(args[1:])
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	trace := flags.String("trace", "", "channel admission probe correlation ID")
	workflow := flags.String("workflow", "", "workflow ID for checkpoint export")
	epoch := flags.String("epoch", "", "new ownership operation UUID")
	address := flags.String("url", healthURL(), "health endpoint")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	switch args[0] {
	case "approve-counsel-route":
		cfg, err := config.Load()
		socket := os.Getenv("ORPHEUS_MM_ROUTE_SIGNER_SOCKET")
		if len(args) != 1 || err != nil || !filepath.IsAbs(socket) {
			return errors.New("route decision unavailable")
		}
		ctx, stop := context.WithTimeout(ctx, 60*time.Second)
		defer stop()
		if service.ApproveCounselRoute(ctx, cfg, os.Stdin, routeSigner(ctx, socket)) != nil {
			return errors.New("route decision unavailable")
		}
		return nil
	case "healthcheck":
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, *address, nil)
		if err != nil {
			return err
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			return errors.New("health endpoint unavailable")
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != 200 {
			return errors.New("unhealthy")
		}
		return nil
	case "validate":
		cfg, err := config.Load()
		if err == nil {
			if len(cfg.Workflows) == 1 && cfg.Workflows[0].AgentID == "counsel" && cfg.Workflows[0].ID == "counsel-mattermost-participants" {
				if _, err = fmt.Fprintln(os.Stdout, "Counsel transition v1.\nCounsel reviewed answers v1."); err != nil {
					return err
				}
			}
			_, err = fmt.Fprintln(os.Stdout, "Configuration valid.")
		}
		return err
	case "list-channel-admission-bindings", "check-channel-admission":
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		if args[0] == "check-channel-admission" {
			return service.CheckChannelAdmission(ctx, cfg, *trace, os.Stdin, os.Stdout)
		}
		routes, err := service.ChannelAdmissionBindings(cfg)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(routes)
	case "export-checkpoint":
		return exportCheckpoint(ctx, *workflow, *epoch)
	case "serve":
		return serve(ctx)
	default:
		return errors.New("unknown command")
	}
}
func serve(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	bearer, err := config.Secret(cfg.Orpheus.TokenEnv)
	if err != nil {
		return err
	}
	api, err := orpheus.New(cfg, bearer)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reload := make(chan config.Config, 1)
	runtime := &service.Manager{Config: cfg, API: api, Reload: reload, Logger: slog.New(slog.NewJSONHandler(os.Stderr, nil))}
	if err := runtime.Init(ctx); err != nil {
		return err
	}
	server := &http.Server{Addr: cfg.Listen, Handler: runtime.Handler(), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	serverErrors := make(chan error, 3)
	closeSockets, err := service.StartScheduleSockets(server.Handler, serverErrors)
	if err != nil {
		return err
	}
	defer closeSockets()
	go func() { serverErrors <- server.ListenAndServe() }()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	for {
		select {
		case err := <-done:
			return err
		case err := <-serverErrors:
			closeSockets()
			cancel()
			<-done
			if !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		case <-hup:
			next, err := config.Load()
			if err != nil {
				slog.Error("configuration reload failed", "error", err.Error())
				continue
			}
			select {
			case reload <- next:
			default:
				slog.Warn("configuration reload already pending")
			}
		}
	}
}

func healthURL() string {
	host, port, err := net.SplitHostPort(cmp.Or(os.Getenv("LISTEN_ADDR"), ":8080"))
	if err != nil {
		return "http://127.0.0.1:8080/healthz"
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	if host == "::" {
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz"
}

// Export has read-only interfaces and never starts the runtime/ingress.
func exportCheckpoint(ctx context.Context, workflow, epoch string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	var selected *config.Workflow
	for _, w := range cfg.StateWorkflows() {
		if w.ID != workflow {
			continue
		}
		if selected != nil {
			return errors.New("checkpoint state_ref must identify one channel")
		}
		selected = &w
	}
	if selected != nil {
		w := *selected
		token, err := config.Secret(cfg.Orpheus.TokenEnv)
		if err != nil {
			return err
		}
		api, err := orpheus.New(cfg, token)
		if err != nil {
			return err
		}
		token, err = config.Secret(w.Mattermost.TokenEnv)
		if err != nil {
			return err
		}
		mm := mattermost.New(w.Mattermost.BaseURL, token, cfg.HTTPTimeout.Value())
		checkpoint, err := service.ExportCheckpoint(ctx, w, api, mm, epoch)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(checkpoint)
	}
	return errors.New("checkpoint workflow not found")
}
