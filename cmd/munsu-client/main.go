// Command munsu-client uses the same paired HTTPS endpoints as the browser.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/esc"
	"golang.org/x/term"
)

const usage = "usage: munsu-client https://HOST:PORT cert.pem {activity [--follow] | send TASK/SEAT [--dry-run]}"
const cleanup = "check munsu device list on the host and run munsu device revoke <id> if still paired"

func main() {
	err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "munsu-client:", esc.OneLine(err.Error()))
		os.Exit(1)
	}
}

type client struct {
	origin string
	http   *http.Client
	cookie *http.Cookie
}

func newClient(origin string, data []byte, out io.Writer) (*client, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.TrimSuffix(origin, "/") != "https://"+u.Host {
		return nil, errors.New("expected an https://host:port origin, not a pairing link")
	}
	data = bytes.TrimSpace(data)
	b, rest := pem.Decode(data)
	if b == nil || b.Type != "CERTIFICATE" || len(rest) != 0 || len(b.Headers) != 0 || bytes.Count(data, []byte("-----BEGIN ")) != 1 || !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) {
		return nil, errors.New("copy only tls/cert.pem, never key.pem; expected one CERTIFICATE block")
	}
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, errors.New("invalid certificate")
	}
	if err := cert.VerifyHostname(u.Hostname()); err != nil {
		return nil, errors.New("certificate does not cover this host")
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 20 * time.Second}
	h := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	sum := sha256.Sum256(cert.Raw)
	fmt.Fprintln(out, "Compare with serve before entering the code. SHA-256", strings.ReplaceAll(fmt.Sprintf("% X", sum), " ", ":"))
	return &client{origin: "https://" + u.Host, http: h}, nil
}

func (c *client) request(ctx context.Context, path string, form url.Values, cursor string) (*http.Response, error) {
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, body)
	if err != nil {
		return nil, errors.New("invalid workbench request")
	}
	req.Header.Set("Accept", "application/json")
	if strings.Contains(path, "follow=1") {
		req.Header.Set("Accept", "text/event-stream")
	}
	if form == nil {
		req.Header.Set("X-Requested-With", "munsu-client")
	} else {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cursor != "" {
		req.Header.Set("Last-Event-ID", cursor)
	}
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	return c.http.Do(req)
}

func (c *client) pair(ctx context.Context, code string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r, err := c.request(ctx, "/pair", url.Values{"code": {code}, "name": {"munsu-client (temporary)"}}, "")
	if err != nil {
		return fmt.Errorf("pairing failed; check the TLS certificate and address; %s", cleanup)
	}
	defer r.Body.Close()
	if r.StatusCode == 303 && r.Header.Get("Location") == "/" {
		for _, ck := range r.Cookies() {
			if ck.Name == "munsu_device" && ck.Secure && ck.HttpOnly && ck.Value != "" {
				c.cookie = ck
				return nil
			}
		}
	}
	return fmt.Errorf("pairing refused (HTTP %d); %s", r.StatusCode, cleanup)
}

func (c *client) logout() error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	r, err := c.request(ctx, "/logout", url.Values{}, "")
	if err == nil {
		r.Body.Close()
		if r.StatusCode == 303 && r.Header.Get("Location") == "/login" {
			return nil
		}
	}
	return errors.New("logout not confirmed; " + cleanup)
}

func (c *client) send(ctx context.Context, to, text string, dry bool) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	form := url.Values{"to": {to}, "text": {text}}
	if dry {
		form.Set("dry", "1")
	}
	r, err := c.request(ctx, "/send", form, "")
	if err == nil {
		defer r.Body.Close()
		_, readErr := io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
		if r.StatusCode == 200 && readErr == nil {
			return nil
		}
		if r.StatusCode >= 400 && r.StatusCode < 500 {
			return fmt.Errorf("send refused (HTTP %d)", r.StatusCode)
		}
	}
	if dry {
		return errors.New("route check failed")
	}
	return errors.New("send outcome unknown; check the workbench before sending again")
}

// Do not let the password reader buffer any part of a pasted message.
type codeInput struct {
	in *os.File
	io.Writer
}

func (r codeInput) Read(p []byte) (int, error) {
	return r.in.Read(p[:min(len(p), 1)])
}

func readCode(in *os.File) (code string, err error) {
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	defer signal.Stop(interrupt)
	fd := int(in.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, term.Restore(fd, state)) }()

	// In raw mode the terminal reader handles Ctrl-C as input. An external
	// SIGINT must restore the terminal even if the read is still blocked.
	t := term.NewTerminal(codeInput{in, io.Discard}, "")
	done := make(chan struct{})
	var line string
	var readErr error
	go func() {
		line, readErr = t.ReadPassword("")
		close(done)
	}()
	select {
	case <-interrupt:
		return "", errors.New("interrupted")
	case <-done:
		return line, readErr
	}
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) (err error) {
	if len(args) < 3 {
		return errors.New(usage)
	}
	activity := args[2] == "activity" && (len(args) == 3 || len(args) == 4 && args[3] == "--follow")
	send := args[2] == "send" && (len(args) == 4 || len(args) == 5 && args[4] == "--dry-run") && strings.Contains(args[3], "/")
	if !activity && !send {
		return errors.New(usage)
	}
	file, err := os.Open(args[1])
	if err != nil {
		return errors.New("cannot open tls/cert.pem")
	}
	data, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
	file.Close()
	if err != nil || len(data) > 64<<10 {
		return errors.New("cannot read tls/cert.pem")
	}
	c, err := newClient(args[0], data, out)
	if err != nil {
		return err
	}
	defer c.http.CloseIdleConnections()
	fmt.Fprint(out, "Pairing code: ")
	sc := bufio.NewScanner(in)
	sc.Buffer(nil, 256<<10)
	var code string
	var hidden bool
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		code, err = readCode(f)
		hidden = true
		fmt.Fprintln(out)
		if err != nil {
			return errors.New("cannot read pairing code")
		}
	} else if sc.Scan() {
		code = sc.Text()
	}
	if code == "" {
		return errors.New("pairing code required on stdin")
	}
	dry := send && len(args) == 5
	var text string
	if send && !dry {
		fmt.Fprint(out, "Message (one line): ")
		ok := sc.Scan()
		// A CRLF pasted at the hidden prompt leaves its LF as an empty line. Refusing
		// there would leave the pasted message for the shell to run.
		if ok && hidden && sc.Text() == "" {
			ok = sc.Scan()
		}
		if !ok {
			if errors.Is(sc.Err(), bufio.ErrTooLong) {
				return errors.New("message too long; enter a line shorter than 256 KiB")
			}
			return errors.New("message required on stdin")
		}
		text = sc.Text()
		if text == "" {
			return errors.New("empty message; nothing was sent, run it again and enter one line")
		}
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	if err := c.pair(ctx, code); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.logout()) }()
	if activity {
		return c.activity(ctx, out, len(args) == 4)
	}
	if err := c.send(ctx, args[3], text, dry); err != nil {
		return err
	}
	if dry {
		fmt.Fprintln(out, "Route accepted; nothing sent")
	} else {
		fmt.Fprintln(out, "Message accepted by host; delivery not confirmed. Check the workbench to see whether the seat is running.")
	}
	return nil
}
