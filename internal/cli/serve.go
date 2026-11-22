package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os/signal"
	"regexp"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/api"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/spf13/cobra"
)

func (a *app) serveCmd() *cobra.Command {
	var listen string
	var endpoints []string
	c := &cobra.Command{
		Use: "serve", Short: "Serve the local HTTP API and outbound webhooks", GroupID: "admin",
		Long: "Serve the bearer-authenticated HTTP API on loopback until Ctrl-C, SIGTERM or SIGHUP. Store the API token in ~/.munsu/secrets/api-token. Each --webhook is an outbound receiver for task lifecycle events; with any receiver, also store a signing secret in ~/.munsu/secrets/webhook-secret. Run the watcher separately.",
		Example: `munsu serve
munsu serve --listen 127.0.0.1:7374 --webhook https://example.com/munsu`,
		Args: args(0, 0), Annotations: opens(openHome),
		RunE: func(c *cobra.Command, _ []string) error {
			if a.e.Task != "" || a.e.Seat != "" {
				return errors.New("munsu serve runs outside a seat")
			}
			addr, err := netip.ParseAddrPort(listen)
			if err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" {
				return errors.New("--listen must be a literal loopback address with a port (for example 127.0.0.1:7373)")
			}
			for i, target := range endpoints {
				if err := api.ValidateWebhook(target); err != nil {
					return fmt.Errorf("--webhook %d: %w", i+1, err)
				}
			}
			h := a.e.Home
			token, err := readAPISecret(h.Secrets("api-token"))
			if err != nil {
				return err
			}
			logger := log.New(a.err, "munsu serve: ", log.LstdFlags)
			var hooks *api.Webhooks
			if len(endpoints) > 0 {
				secret, err := readAPISecret(h.Secrets("webhook-secret"))
				if err != nil {
					return err
				}
				if secret == token {
					return errors.New("api-token and webhook-secret must be different")
				}
				hooks, err = api.NewWebhooks(h, endpoints, secret, logger)
				if err != nil {
					return err
				}
			}
			runner := plugin.CallerRunner()
			handler := api.Handler(h, token, func() (task.Env, error) {
				cfg, err := config.Load(h)
				if err != nil {
					return task.Env{}, err
				}
				b := *a
				b.runner = runner
				b.env(h, cfg)
				return b.e, nil
			}, logger)
			ctx, stop := signal.NotifyContext(c.Context(), runner.Signals()...)
			defer stop()
			return serveHTTP(ctx, addr, handler, hooks, logger)
		},
	}
	c.Flags().StringVar(&listen, "listen", "127.0.0.1:7373", "listen on a literal loopback address and port")
	c.Flags().StringArrayVar(&endpoints, "webhook", nil, "send task events to this URL (repeatable)")
	return c
}

var apiSecret = regexp.MustCompile(`^[A-Za-z0-9._~-]{32,128}$`)

func readAPISecret(path string) (string, error) {
	f, err := store.OpenNoFollow(path)
	if err != nil {
		return "", fmt.Errorf("%w; create a private secret with openssl rand -hex 32", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must not be readable or writable by others; run chmod 600 on it", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(data))
	if len(data) > 1024 || !apiSecret.MatchString(secret) {
		return "", fmt.Errorf("%s must contain 32-128 URL-safe characters; use openssl rand -hex 32", path)
	}
	return secret, nil
}

func serveHTTP(ctx context.Context, addr netip.AddrPort, handler http.Handler, hooks *api.Webhooks, logger *log.Logger) error {
	ln, err := net.Listen("tcp", addr.String())
	if err != nil {
		return err
	}
	if hooks != nil {
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			hooks.Run(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
	}
	server := &http.Server{Handler: handler, ErrorLog: logger, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	logger.Printf("listening on http://%s", ln.Addr())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			server.Close()
			return err
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
