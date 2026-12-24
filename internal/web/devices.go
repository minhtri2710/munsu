package web

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/minhtri2710/munsu/internal/device"
	"github.com/minhtri2710/munsu/internal/qr"
)

// devicesView is the devices page: the paired devices, and whether this request may mint a
// pairing code.
type devicesView struct {
	On      bool
	CanPair bool
	List    []device.Device
	Error   string
}

// mintView is a fresh pairing code: its link, as text and as a QR code, and its expiry.
type mintView struct {
	URL     string
	QR      templ.Component
	Expires time.Time
}

// pairView is the confirm page of a pairing link.
type pairView struct {
	Code, Name string
}

func (s *server) devices(w http.ResponseWriter, r *http.Request) {
	v := devicesView{On: s.cfg.LAN != nil, CanPair: s.cfg.LAN != nil && whoOf(r).device == "" && s.local(r)}
	if v.On {
		var err error
		if v.List, err = s.cfg.LAN.Devices.List(); err != nil {
			s.cfg.Log.Printf("web: devices.yaml: %v", err)
			v.Error = "devices.yaml does not read; see the munsu serve logs"
		}
	}
	s.render(w, r, http.StatusOK, devicesPage(v))
}

// mint makes a pairing code for a loopback sign-in or bearer; a device or a LAN request may not.
func (s *server) mint(w http.ResponseWriter, r *http.Request) {
	const title, back = "Pair a device", "/devices"
	if s.cfg.LAN == nil {
		s.respond(w, r, http.StatusConflict, title, back, outcome{Kind: kindRefused, Title: "Refused",
			Why: "LAN pairing is off", Step: "run munsu serve --lan"})
		return
	}
	if whoOf(r).device != "" || !s.local(r) {
		s.respond(w, r, http.StatusForbidden, title, back, outcome{Kind: kindRefused, Title: "Refused",
			Why: "only the workbench on this machine's loopback address mints a pairing code", Step: "open the workbench on this machine"})
		return
	}
	code, exp := s.cfg.LAN.Pairing.Mint()
	link := s.cfg.LAN.URL + "/pair?code=" + url.QueryEscape(code)
	sym, err := qr.Encode(link, qr.M)
	if err != nil {
		status, o := s.internal(r, title, err)
		s.respond(w, r, status, title, back, o)
		return
	}
	v := mintView{URL: link, QR: templ.Raw(string(sym.SVG(4))), Expires: exp}
	if r.Header.Get("HX-Request") != "" {
		s.render(w, r, http.StatusOK, mintCode(v))
		return
	}
	s.render(w, r, http.StatusOK, mintPage(v))
}

func (s *server) revoke(w http.ResponseWriter, r *http.Request) {
	const title, back = "Revoke a device", "/devices"
	if s.cfg.LAN == nil {
		s.respond(w, r, http.StatusConflict, title, back, outcome{Kind: kindRefused, Title: "Refused",
			Why: "LAN pairing is off", Step: "revoke it with munsu device revoke"})
		return
	}
	id := r.PathValue("id")
	switch err := s.cfg.LAN.Devices.Revoke(id); {
	case errors.Is(err, device.ErrNoDevice):
		s.respond(w, r, http.StatusNotFound, title, back, outcome{Kind: kindError, Title: "No such device",
			Why: "no paired device has id " + id, Step: "pick one from the device list"})
	case err != nil:
		status, o := s.internal(r, title, err)
		s.respond(w, r, status, title, back, o)
	case r.Header.Get("HX-Request") != "":
		s.respond(w, r, http.StatusOK, title, back, outcome{Kind: kindDone, Title: "Device revoked"})
	default:
		http.Redirect(w, r, "/devices", http.StatusSeeOther)
	}
}

// pairPage is a pairing link's confirm page. It checks the code without using it up, so a
// link preview or prefetch cannot spend it.
func (s *server) pairPage(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	if err := s.cfg.LAN.Pairing.Peek(code, device.Source(r.RemoteAddr)); err != nil {
		s.pairRefused(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, pairPage(pairView{Code: code, Name: deviceHint(r.UserAgent())}))
}

// pair uses up the code and pairs the device: its token goes only into its cookie.
func (s *server) pair(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "the pairing form did not parse", http.StatusBadRequest)
		return
	}
	if err := s.cfg.LAN.Pairing.Redeem(r.PostForm.Get("code"), device.Source(r.RemoteAddr)); err != nil {
		s.pairRefused(w, r, err)
		return
	}
	d, token, err := s.cfg.LAN.Devices.Add(r.PostForm.Get("name"))
	if err != nil {
		s.cfg.Log.Printf("web: pairing: devices.yaml: %v", err)
		s.render(w, r, http.StatusInternalServerError, pairDone("The device was not paired", "munsu could not write devices.yaml; see the munsu serve logs, then pair again"))
		return
	}
	s.cfg.Log.Printf("web: paired device %s from %s", d.ID, device.Source(r.RemoteAddr))
	http.SetCookie(w, &http.Cookie{Name: deviceCookie, Value: token, Path: "/", MaxAge: int(deviceTTL / time.Second),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *server) pairRefused(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusUnauthorized
	if errors.Is(err, device.ErrThrottled) {
		status = http.StatusTooManyRequests
		w.Header().Set("Retry-After", "60")
	}
	s.render(w, r, status, pairDone("This pairing link does not work", err.Error()+". Mint a new code on the paired machine with munsu serve --lan or the workbench's Devices page."))
}

// deviceHint is a short name for a device from its User-Agent, for the pairing form.
func deviceHint(ua string) string {
	for _, k := range []struct{ in, name string }{
		{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"}, {"Macintosh", "Mac"},
		{"Windows", "Windows"}, {"CrOS", "Chromebook"}, {"Linux", "Linux"},
	} {
		if strings.Contains(ua, k.in) {
			return k.name
		}
	}
	return "phone"
}
