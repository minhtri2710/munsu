package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/api"
	"github.com/minhtri2710/munsu/internal/config"
	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/plugin"
	"github.com/minhtri2710/munsu/internal/qr"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
	"github.com/minhtri2710/munsu/internal/web"
	"github.com/spf13/cobra"
)

func (a *app) serveCmd() *cobra.Command {
	var listen, lanHost string
	var lan, parentStdin bool
	var endpoints []string
	c := &cobra.Command{
		Use: "serve", Short: "Serve the local HTTP API and outbound webhooks", GroupID: "admin",
		Long: "Serve the bearer-authenticated HTTP API under /v1/ and the browser workbench at / on loopback until Ctrl-C or SIGTERM. serve makes the API token in ~/.munsu/secrets/api-token on its first start (a private file; one that exists is never replaced) and prints a one-time link that signs this machine's browser in, good for 5 minutes; the workbench's sign-in page takes the same token once and keeps a session cookie. Each --webhook is an outbound receiver for task lifecycle events; with any receiver, also store a signing secret in ~/.munsu/secrets/webhook-secret. SIGHUP rereads both; serve keeps the old ones if the new ones are invalid. Run the watcher separately.\n\n" +
			"--lan serves the workbench to phones and other devices on the LAN, over HTTPS only, on 0.0.0.0:7373 unless --listen says otherwise. serve keeps a self-signed certificate in ~/.munsu/tls/, made on first use, and prints its SHA-256 fingerprint and a one-time pairing code as a QR code that works for 5 minutes; the workbench's Devices page on this machine mints more. A paired device gets its own sign-in; munsu device list shows them and munsu device revoke ends one. The API token and /v1/ still answer only on loopback.",
		Example: `munsu serve
munsu serve --listen 127.0.0.1:7374 --webhook https://example.com/munsu
munsu serve --lan
munsu serve --lan --lan-host 192.168.1.20`,
		Args: args(0, 0), Annotations: opens(openHome),
		RunE: func(c *cobra.Command, _ []string) error {
			if a.e.Task != "" || a.e.Seat != "" {
				return errors.New("munsu serve runs outside a seat")
			}
			if parentStdin {
				in, ok := a.in.(*os.File)
				if !ok {
					return errors.New("--parent-stdin requires a pipe on stdin")
				}
				if st, err := in.Stat(); err != nil || st.Mode()&os.ModeNamedPipe == 0 {
					return errors.New("--parent-stdin requires a pipe on stdin")
				}
			}
			if lan && !c.Flags().Changed("listen") {
				listen = lanListen
			}
			addr, err := listenAddr(listen, lan, lanHost)
			if err != nil {
				return err
			}
			for i, target := range endpoints {
				if err := api.ValidateWebhook(target); err != nil {
					return fmt.Errorf("--webhook %d: %w", i+1, err)
				}
			}
			h := a.e.Home
			logger := log.New(a.err, "munsu serve: ", log.LstdFlags)
			if err := ensureAPIToken(h, logger); err != nil {
				return err
			}
			keys, err := loadKeys(h, len(endpoints) > 0)
			if err != nil {
				return err
			}
			creds := api.NewCreds(keys)
			var hooks *api.Webhooks
			if len(endpoints) > 0 {
				if hooks, err = api.NewWebhooks(h, endpoints, creds, logger); err != nil {
					return err
				}
			}
			var lanCfg *web.LAN
			var tlsCfg *tls.Config
			if lan {
				if lanCfg, tlsCfg, err = a.lanSetup(h, addr, lanHost, logger); err != nil {
					return err
				}
			}
			runner := plugin.CallerRunner()
			codes := device.NewPairing(pairTTL)
			handler, err := serveHandler(h, creds, lanCfg, codes, func() (task.Env, error) {
				cfg, err := config.Load(h)
				if err != nil {
					return task.Env{}, err
				}
				b := *a
				b.runner = runner
				b.env(h, cfg)
				return b.e, nil
			}, logger)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(c.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if parentStdin {
				go func() {
					_, _ = io.Copy(io.Discard, a.in)
					stop()
				}()
			}
			hup := make(chan os.Signal, 1)
			signal.Notify(hup, syscall.SIGHUP)
			defer signal.Stop(hup)
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case <-hup:
						reloadKeys(h, len(endpoints) > 0, creds, logger)
					}
				}
			}()
			network := "tcp"
			if addr.Addr().Is4() {
				// Only the address asked for: "tcp" would take 0.0.0.0 as every IPv6 address too.
				network = "tcp4"
			}
			ln, err := net.Listen(network, addr.String())
			if errors.Is(err, syscall.EADDRINUSE) {
				return fmt.Errorf("%w; another munsu serve may be running there: stop it, or pass --listen with another port", err)
			}
			if err != nil {
				return err
			}
			if lanCfg != nil {
				if err := a.printPairing(lanCfg, tlsCfg, ln.Addr()); err != nil {
					ln.Close()
					return err
				}
			}
			if err := a.printOpen(codes, ln.Addr(), tlsCfg != nil); err != nil {
				ln.Close()
				return err
			}
			return serveHTTP(ctx, ln, tlsCfg, handler, hooks, logger)
		},
	}
	c.Flags().StringVar(&listen, "listen", "127.0.0.1:7373", "listen on a literal loopback address and port; with --lan, any literal address (default 0.0.0.0:7373)")
	c.Flags().BoolVar(&parentStdin, "parent-stdin", false, "stop when the parent closes the pipe on stdin (desktop launcher)")
	c.Flags().BoolVar(&lan, "lan", false, "serve the workbench over HTTPS to devices on the LAN that pair with a one-time code")
	c.Flags().StringVar(&lanHost, "lan-host", "", "with --lan, the address or name devices reach this machine at (default: its private IPv4 address)")
	c.Flags().StringArrayVar(&endpoints, "webhook", nil, "send task events to this URL (repeatable)")
	return c
}

// lanListen is --listen's default with --lan.
const lanListen = "0.0.0.0:7373"

// listenAddr is --listen: a literal loopback address and port, or with --lan any literal address.
func listenAddr(listen string, lan bool, lanHost string) (netip.AddrPort, error) {
	if !lan && lanHost != "" {
		return netip.AddrPort{}, errors.New("--lan-host takes effect only with --lan")
	}
	addr, err := netip.ParseAddrPort(listen)
	switch {
	case err != nil || addr.Addr().Zone() != "":
		return netip.AddrPort{}, errors.New("--listen must be a literal address with a port (for example 127.0.0.1:7373)")
	case !lan && !addr.Addr().IsLoopback():
		return netip.AddrPort{}, errors.New("--listen must be a literal loopback address with a port (for example 127.0.0.1:7373); serve listens on the LAN only with --lan, over HTTPS with paired devices")
	}
	return addr, nil
}

// pairTTL is how long serve's pairing codes work; tests shorten it.
var pairTTL = device.PairTTL

// advertise is the machine's address --lan advertises without --lan-host; tests replace it to
// find none.
var advertise = device.LANHost

// hostName is what --lan-host may be: an IP literal or a DNS name.
var hostName = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,62}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,62}[A-Za-z0-9])?)*$`)
})

// lanSetup is --lan's host to advertise, its certificate and its pairing: --lan-host, else the
// address serve listens on when that is one address, else the machine's private IPv4 address.
func (a *app) lanSetup(h store.Home, addr netip.AddrPort, lanHost string, logger *log.Logger) (*web.LAN, *tls.Config, error) {
	host := lanHost
	switch ip, err := netip.ParseAddr(host); {
	case host == "" && !addr.Addr().IsUnspecified():
		host = addr.Addr().Unmap().String()
	case host == "":
		if host, err = advertise(); err != nil {
			return nil, nil, fmt.Errorf("--lan found no address to advertise: %w; pass --lan-host", err)
		}
	case err == nil && (ip.Zone() != "" || ip.IsUnspecified()), err != nil && !hostName().MatchString(host):
		return nil, nil, errors.New("--lan-host must be a specific IP address without a zone or a DNS name")
	case err == nil:
		host = ip.Unmap().String()
	}
	cert, err := device.LoadCert(h, []string{host}, time.Now())
	if err != nil {
		return nil, nil, fmt.Errorf("serve's TLS certificate in %s: %w", h.TLS(), err)
	}
	if cert.Made {
		logger.Printf("made a new self-signed certificate in %s", h.TLS())
	}
	return &web.LAN{Devices: device.NewStore(h), Pairing: device.NewPairing(pairTTL), URL: host},
		&tls.Config{Certificates: []tls.Certificate{cert.TLS}, MinVersion: tls.VersionTLS12}, nil
}

// printPairing completes lan's URL with the port serve listens on, mints the first pairing
// code and prints it as a QR code with its link, its expiry and the certificate's fingerprint,
// to the terminal only: the code is a secret the logger never sees.
func (a *app) printPairing(lan *web.LAN, tc *tls.Config, at net.Addr) error {
	_, port, err := net.SplitHostPort(at.String())
	if err != nil {
		return err
	}
	lan.URL = "https://" + net.JoinHostPort(lan.URL, port)
	code, exp := lan.Pairing.Mint()
	link := lan.URL + "/pair?code=" + code
	sym, err := qr.Encode(link, qr.M)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Pair a device: scan this code, or open the link, on the device.\n\n")
	if err := sym.Terminal(a.out, true); err != nil {
		return err
	}
	_, err = fmt.Fprintf(a.out, "\n  %s\n  works once, until %s; mint more on the workbench's Devices page\n  certificate SHA-256 %s\n\n",
		link, exp.Format("15:04:05"), device.Fingerprint(tc.Certificates[0].Leaf.Raw))
	return err
}

// printOpen mints the one-click sign-in code and prints its link to the terminal only: the code
// is a secret the logger never sees. The link names a loopback address the browser on this
// machine reaches, whatever address serve listens on.
func (a *app) printOpen(codes *device.Pairing, at net.Addr, tlsOn bool) error {
	ap, err := netip.ParseAddrPort(at.String())
	if err != nil {
		return err
	}
	ip := ap.Addr().Unmap()
	switch {
	case ip.IsUnspecified():
		loop := netip.IPv6Loopback()
		if ip.Is4() {
			loop = netip.MustParseAddr("127.0.0.1")
		}
		ap = netip.AddrPortFrom(loop, ap.Port())
	case !ip.IsLoopback():
		// Bound to one non-loopback address, so /open cannot be reached from loopback; mint
		// no unusable code.
		return nil
	}
	scheme := map[bool]string{true: "https", false: "http"}[tlsOn]
	code, exp := codes.Mint()
	_, err = fmt.Fprintf(a.out, "Open the workbench: %s://%s/open?code=%s\n  works once, until %s; /login takes the API token otherwise\n\n", scheme, ap, code, exp.Format("15:04:05"))
	return err
}

// serveHandler mounts the API under /v1/ and the workbench everywhere else; both check the
// API token creds holds now, so a SIGHUP reload reaches both. With lan, /v1/ refuses every
// request from an address other than loopback. codes are the one-time codes of the workbench's
// /open link.
func serveHandler(h store.Home, creds *api.Creds, lan *web.LAN, codes *device.Pairing, load func() (task.Env, error), logger *log.Logger) (http.Handler, error) {
	wb, err := web.New(web.Config{Home: h, Load: load, Log: logger, LAN: lan, Events: api.EventsHandler(h, logger), Activity: api.ActivityHandler(h, logger),
		Open: &web.LocalOpen{Codes: codes, Token: func() string { return creds.Load().Token }},
		Auth: func(token string) bool {
			got, want := sha256.Sum256([]byte(token)), sha256.Sum256([]byte(creds.Load().Token))
			return subtle.ConstantTimeCompare(got[:], want[:]) == 1
		}})
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	v1 := api.Handler(h, creds, load, logger)
	if lan != nil {
		v1 = loopbackOnly(v1)
	}
	mux.Handle("/v1/", v1)
	mux.Handle("/", wb)
	return mux, nil
}

// ensureAPIToken makes secrets/api-token, 32 random bytes as hex in a private file, when none
// exists. It never replaces what is there: a file of any kind, valid or not, is left for
// loadKeys to check, so a bad one still refuses the start. The webhook secret is never made.
func ensureAPIToken(h store.Home, logger *log.Logger) error {
	if _, err := os.Lstat(h.Secrets()); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(h.Secrets(), 0o700); err != nil {
			return err
		}
	}
	rt, err := openSecrets(h)
	if err != nil {
		return err
	}
	defer rt.Close()
	path := h.Secrets("api-token")
	if _, err := rt.Lstat("api-token"); !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	f, err := rt.OpenFile("api-token", os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString(hex.EncodeToString(raw[:]) + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		rt.Remove("api-token")
		return err
	}
	logger.Printf("made a new API token in %s", path)
	return nil
}

// openSecrets opens secrets/ for its reads and writes only while it is a private dir and no
// link: the mode is read from the opened dir, which is the one the Lstat saw, so a dir swapped
// in after the check is refused, not read. It makes and repairs nothing.
func openSecrets(h store.Home) (*os.Root, error) {
	dir := h.Secrets()
	private := fmt.Errorf("%s must be a private dir (mode 700), not a link; run chmod 700 on it", dir)
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, private
	}
	rt, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if got, err := rt.Stat("."); err != nil || !os.SameFile(fi, got) || got.Mode().Perm()&0o077 != 0 {
		rt.Close()
		return nil, cmp.Or(err, private)
	}
	return rt, nil
}

// loadKeys reads, through openSecrets, the API token and, for webhooks, the signing secret, both
// as readAPISecret checks them.
func loadKeys(h store.Home, webhooks bool) (api.Keys, error) {
	rt, err := openSecrets(h)
	if err != nil {
		return api.Keys{}, err
	}
	defer rt.Close()
	token, err := readAPISecret(rt, h.Secrets("api-token"))
	if err != nil || !webhooks {
		return api.Keys{Token: token}, err
	}
	secret, err := readAPISecret(rt, h.Secrets("webhook-secret"))
	if err == nil && secret == token {
		err = errors.New("api-token and webhook-secret must be different")
	}
	return api.Keys{Token: token, Secret: secret}, err
}

// reloadKeys stores the credentials loadKeys reads now, or keeps the current ones if they are
// invalid.
func reloadKeys(h store.Home, webhooks bool, creds *api.Creds, logger *log.Logger) {
	keys, err := loadKeys(h, webhooks)
	if err != nil {
		logger.Printf("SIGHUP: kept the current credentials: %v", err)
		return
	}
	creds.Store(keys)
	logger.Print("SIGHUP: reloaded credentials")
}

var apiSecret = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9._~-]{32,128}$`) })

func readAPISecret(rt *os.Root, path string) (string, error) {
	f, err := store.OpenNoFollowAt(rt, filepath.Base(path), path)
	if err != nil {
		return "", fmt.Errorf("%w; create a private secret with openssl rand -hex 32", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s must be a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must not be readable or writable by others; run chmod 600 on it", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(data))
	if len(data) > 1024 || !apiSecret().MatchString(secret) {
		return "", fmt.Errorf("%s must contain 32-128 URL-safe characters; use openssl rand -hex 32", path)
	}
	return secret, nil
}

// loopbackOnly refuses a request from an address other than loopback, as /v1/ is with --lan.
func loopbackOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !device.Loopback(r.RemoteAddr) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"the API answers only on loopback"}`+"\n")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// serveHTTP serves handler on ln, over TLS only when tc is set, until ctx ends.
func serveHTTP(ctx context.Context, ln net.Listener, tc *tls.Config, handler http.Handler, hooks *api.Webhooks, logger *log.Logger) error {
	scheme := "http"
	if tc != nil {
		ln, scheme = tls.NewListener(ln, tc), "https"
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
	logger.Printf("listening on %s://%s", scheme, ln.Addr())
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
