package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/minhtri2710/munsu/internal/device"
)

const (
	deviceCookie = "munsu_device"
	// deviceTTL is the device cookie's Max-Age, the most browsers keep.
	deviceTTL = 400 * 24 * time.Hour
)

// who is the principal admit let in: this machine, or a paired device. The zero who is nobody.
type who struct {
	local  bool
	device string
}

type whoKey struct{}

func whoOf(r *http.Request) who {
	w, _ := r.Context().Value(whoKey{}).(who)
	return w
}

// principalHeader carries marker on every answer to an admitted request.
const principalHeader = "X-Munsu-Principal"

// marker names p to its own pages, so one that held a principal's data drops it once another
// answers. It names the home and the assets too: another home's serve, or a build with other
// assets, takes its pages anew, and a restart of the same serve keeps them. It says nothing of the
// credential, and nothing accepts it as one.
func (s *server) marker(p who) string {
	m := sha256.Sum256(fmt.Appendf(nil, "%q %s %t %q", s.cfg.Home.Root, assets().hash, p.local, p.device))
	return hex.EncodeToString(m[:16])
}

// live reports whether a principal is still admitted: this machine always, a device until it is
// revoked.
func (s *server) live(w who) bool {
	return w.local || w.device != "" && s.cfg.LAN != nil && s.cfg.LAN.Devices.Known(w.device)
}

// admit is the workbench's one check of who sends r; it stands before every route. A paired
// device is known by its cookie. This machine needs no credential: its request comes from a
// loopback address and names the listener by one. With LAN pairing on, a request from another
// address passes as nobody, whom only the pairing pages and static files serve. ok is false for a
// request that gets nothing.
//
// A page of another site can make the browsers of this machine send requests here, and with a
// name of its own that resolves to loopback it would even read the answers. So another site's
// request passes only when it opens a page of its own, a top-level navigation, and the Host is
// compared as an address, never resolved.
func (s *server) admit(r *http.Request) (p who, ok bool) {
	origin, site := r.Header.Get("Origin"), r.Header.Get("Sec-Fetch-Site")
	switch site {
	case "", "none":
	case "same-origin":
		if origin == "null" {
			// A form post says so under the pages' own no-referrer policy.
			origin = ""
		}
	default:
		if r.Header.Get("Sec-Fetch-Mode") != "navigate" || r.Header.Get("Sec-Fetch-Dest") != "document" {
			return who{}, false
		}
	}
	if origin != "" {
		if u, err := url.Parse(origin); err != nil || u.Host != r.Host {
			return who{}, false
		}
	}
	if c, err := r.Cookie(deviceCookie); err == nil && s.cfg.LAN != nil {
		d, err := s.cfg.LAN.Devices.Check(c.Value)
		if err == nil {
			return who{device: d.ID}, true
		}
		if !errors.Is(err, device.ErrToken) {
			s.cfg.Log.Printf("web: %s %s: devices.yaml: %v", r.Method, r.URL.Path, err)
		}
	}
	if !device.Loopback(r.RemoteAddr) {
		return who{}, s.cfg.LAN != nil
	}
	if !loopbackHost(r) {
		return who{}, false
	}
	// A proxy on this machine sends on requests that are not its own.
	for _, k := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Real-Ip", "Via"} {
		if len(r.Header.Values(k)) > 0 {
			return who{}, false
		}
	}
	return who{local: true}, true
}

// loopbackHost reports whether r's Host is localhost or a literal loopback address, with the port
// of the listener that took r.
func loopbackHost(r *http.Request) bool {
	at, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if !ok {
		return false
	}
	if strings.ToLower(r.Host) == "localhost:"+strconv.Itoa(at.Port) {
		return true
	}
	ap, err := netip.ParseAddrPort(r.Host)
	ip := ap.Addr()
	return err == nil && int(ap.Port()) == at.Port && (ip.Is4() && ip.IsLoopback() || ip == netip.IPv6Loopback())
}

// gate puts admit before every route of the workbench.
func (s *server) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.admit(r)
		if !ok {
			http.Error(w, "refused: open the workbench on the machine that runs munsu, at the address munsu serve printed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), whoKey{}, p)))
	})
}

// authed admits this machine and paired devices. For anyone else, whom gate lets in only with LAN
// pairing on, a page navigation gets the page that says how to pair, and anything else 401.
func (s *server) authed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := whoOf(r); {
		case p != who{}:
			w.Header().Set(principalHeader, s.marker(p))
			next.ServeHTTP(w, r)
		case navigates(r):
			s.render(w, r, http.StatusUnauthorized, unpairedPage())
		default:
			w.Header().Set("HX-Redirect", "/")
			http.Error(w, "pair this device first", http.StatusUnauthorized)
		}
	})
}

// logout is a paired device's sign-out: it unpairs the device, since its token goes with the
// cookie. This machine has no sign-in to end.
func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	p := whoOf(r)
	if p.device == "" {
		s.render(w, r, http.StatusNotFound, notFoundPage())
		return
	}
	if err := s.cfg.LAN.Devices.Revoke(p.device); err != nil && !errors.Is(err, device.ErrNoDevice) {
		s.cfg.Log.Printf("web: sign-out of device %s: %v", p.device, err)
	}
	http.SetCookie(w, &http.Cookie{Name: deviceCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
		Secure: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
