package device

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestStore: a paired device's token checks and its revoke takes effect on the next check, even
// through another Store; the file holds no token; last-seen is written about once a minute.
func TestStore(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	s := NewStore(h)
	s.now = func() time.Time { return now }
	phone, phoneTok, err := s.Add("  Pixel\x1b[31m 9\n")
	noErr(t, err)
	tablet, tabletTok, err := s.Add("")
	noErr(t, err)
	if phone.Name != "Pixel [31m 9" || tablet.Name != "device" || len(phoneTok) < 26 || phone.ID == tablet.ID {
		t.Fatalf("devices %+v %+v, token length %d", phone, tablet, len(phoneTok))
	}
	data, err := os.ReadFile(h.Devices())
	noErr(t, err)
	if strings.Contains(string(data), phoneTok) || strings.Contains(string(data), tabletTok) || !strings.Contains(string(data), hashOf(phoneTok)) {
		t.Errorf("devices.yaml holds a token or lacks its hash:\n%s", data)
	}
	if fi, err := os.Stat(h.Devices()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("devices.yaml mode %v %v, want 0600", fi.Mode(), err)
	}

	// Another Store, as the CLI's munsu device revoke is, revokes; this one sees it next time.
	noErr(t, NewStore(h).Revoke(phone.ID))
	for _, c := range []struct {
		name, token string
		want        error
	}{
		{"revoked token", phoneTok, ErrToken},
		{"other device's token", tabletTok, nil},
		{"wrong token", "x" + tabletTok, ErrToken},
		{"empty token", "", ErrToken},
	} {
		if _, err := s.Check(c.token); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if err := s.Revoke(phone.ID); !errors.Is(err, ErrNoDevice) {
		t.Errorf("second revoke: %v, want ErrNoDevice", err)
	}
	if s.Known(phone.ID) || !s.Known(tablet.ID) {
		t.Error("Known does not follow the revoke")
	}

	// last-seen: unchanged 59s later, written at a minute.
	for _, c := range []struct {
		after time.Duration
		want  time.Time
	}{
		{59 * time.Second, now},
		{time.Minute, now.Add(time.Minute)},
	} {
		s.now = func() time.Time { return now.Add(c.after) }
		_, err := s.Check(tabletTok)
		noErr(t, err)
		ds, err := NewStore(h).List()
		noErr(t, err)
		if len(ds) != 1 || !ds[0].LastSeen.Equal(c.want) {
			t.Errorf("after %v: %+v, want last seen %v", c.after, ds, c.want)
		}
	}

	// Pairs made at once all land.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, _, err := NewStore(h).Add("x")
			noErr(t, err)
		})
	}
	wg.Wait()
	if ds, err := s.List(); err != nil || len(ds) != 9 {
		t.Errorf("after 8 concurrent pairs: %d devices, %v", len(ds), err)
	}
}

// TestPairing: a code works once and until just before its expiry; a wrong one fails; a source
// that fails too often is throttled, while another is not.
func TestPairing(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	p := NewPairing(PairTTL)
	p.now = func() time.Time { return now }
	at := func(d time.Duration) { p.now = func() time.Time { return now.Add(d) } }

	used, _ := p.Mint()
	expiring, exp := p.Mint()
	if len(used) < 26 || used == expiring || !exp.Equal(now.Add(PairTTL)) {
		t.Fatalf("codes %q %q expire %v", used, expiring, exp)
	}
	for _, c := range []struct {
		name string
		at   time.Duration
		fn   func(code, src string) error
		code string
		want error
	}{
		{"peek does not use it up", 0, p.Peek, used, nil},
		{"first use", 0, p.Redeem, used, nil},
		{"reuse", 0, p.Redeem, used, ErrCode},
		{"wrong code", 0, p.Redeem, "AAAAAAAAAAAAAAAAAAAAAAAAAA", ErrCode},
		{"just before expiry", PairTTL - time.Nanosecond, p.Peek, expiring, nil},
		{"at expiry", PairTTL, p.Redeem, expiring, ErrCode},
	} {
		at(c.at)
		if err := c.fn(c.code, "10.0.0.2"); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}

	// Within the window 10.0.0.2 has failed once (at expiry); 4 more reach the limit, and then
	// even a good code is refused.
	at(PairTTL)
	good, _ := p.Mint()
	for range maxFails - 2 {
		p.Peek("wrong", "10.0.0.2")
	}
	if err := p.Peek(good, "10.0.0.2"); err != nil {
		t.Errorf("one try below the limit: %v", err)
	}
	p.Peek("wrong", "10.0.0.2")
	if err := p.Peek(good, "10.0.0.2"); !errors.Is(err, ErrThrottled) {
		t.Errorf("throttled source: %v, want ErrThrottled", err)
	}
	if err := p.Peek(good, "10.0.0.3"); err != nil {
		t.Errorf("another source: %v", err)
	}
	at(PairTTL + failWindow)
	if err := p.Redeem(good, "10.0.0.2"); err != nil {
		t.Errorf("after the window: %v", err)
	}
	// Live codes stay bounded at maxCodes when minted repeatedly.
	for range maxCodes + 10 {
		p.Mint()
	}
	if len(p.codes) > maxCodes {
		t.Errorf("live codes grew to %d, want <= %d", len(p.codes), maxCodes)
	}
}

// TestLoadCert: the certificate is made once and reused, made again when it does not cover the
// advertised host, expires within 30 days or does not load, and its key is private.
func TestLoadCert(t *testing.T) {
	h := store.Home{Root: t.TempDir()}
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	first, err := LoadCert(h, []string{"192.168.1.20", "127.0.0.1"}, now)
	noErr(t, err)
	leaf := first.TLS.Leaf
	if len(leaf.IPAddresses) != 3 {
		t.Errorf("SANs %v, want 192.168.1.20, 127.0.0.1 and ::1 once each", leaf.IPAddresses)
	}
	if !first.Made || leaf.PublicKeyAlgorithm != x509.ECDSA || leaf.VerifyHostname("192.168.1.20") != nil ||
		leaf.VerifyHostname("::1") != nil || leaf.VerifyHostname("localhost") != nil || leaf.VerifyHostname("127.0.0.1") != nil {
		t.Fatalf("first cert: made %v, %v, SANs %v %v", first.Made, leaf.PublicKeyAlgorithm, leaf.IPAddresses, leaf.DNSNames)
	}
	for _, c := range []struct {
		path string
		mode os.FileMode
	}{{h.TLS(), 0o700 | os.ModeDir}, {h.TLS("key.pem"), 0o600}, {h.TLS("cert.pem"), 0o600}} {
		if fi, err := os.Lstat(c.path); err != nil || fi.Mode() != c.mode {
			t.Errorf("%s: %v %v, want %v", c.path, fi.Mode(), err, c.mode)
		}
	}
	key, err := os.ReadFile(h.TLS("key.pem"))
	noErr(t, err)
	if b, _ := pem.Decode(key); b == nil || b.Type != "PRIVATE KEY" {
		t.Error("key.pem is not a PKCS#8 key")
	}

	for _, c := range []struct {
		name  string
		hosts []string
		at    time.Time
		prep  func()
		made  bool
	}{
		{"same host reuses", []string{"192.168.1.20"}, now, nil, false},
		{"31 days before expiry reuses", []string{"192.168.1.20"}, now.Add(certLife - certRenew - 25*time.Hour), nil, false},
		{"29 days before expiry renews", []string{"192.168.1.20"}, now.Add(certLife - certRenew + 25*time.Hour), nil, true},
		{"a new host renews", []string{"192.168.1.21"}, now, nil, true},
		{"a cert that does not parse renews", []string{"192.168.1.21"}, now, func() { noErr(t, os.WriteFile(h.TLS("cert.pem"), []byte("junk"), 0o600)) }, true},
		{"a key others can read renews", []string{"192.168.1.21"}, now, func() { noErr(t, os.Chmod(h.TLS("key.pem"), 0o644)) }, true},
	} {
		if c.prep != nil {
			c.prep()
		}
		got, err := LoadCert(h, c.hosts, c.at)
		noErr(t, err)
		if got.Made != c.made {
			t.Errorf("%s: made %v, want %v", c.name, got.Made, c.made)
		}
		if !c.made && got.Fingerprint != first.Fingerprint {
			t.Errorf("%s: fingerprint changed", c.name)
		}
	}
	if fi, err := os.Stat(h.TLS("key.pem")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("renewed key mode %v %v", fi.Mode(), err)
	}

	// A link in place of the dir is refused, not followed.
	other := store.Home{Root: t.TempDir()}
	noErr(t, os.Symlink(t.TempDir(), filepath.Join(other.Root, "tls")))
	if _, err := LoadCert(other, nil, now); err == nil || !strings.Contains(err.Error(), "not a link") {
		t.Errorf("tls as a link: %v", err)
	}
	if len(strings.Split(first.Fingerprint, ":")) != 32 {
		t.Errorf("fingerprint %q", first.Fingerprint)
	}
}

func TestLoopback(t *testing.T) {
	for _, c := range []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:5000", true},
		{"[::1]:5000", true},
		{"[::ffff:127.0.0.1]:5000", true},
		{"192.168.1.5:5000", false},
		{"[fe80::1%en0]:5000", false},
		{"bogus", false},
	} {
		if got := Loopback(c.addr); got != c.want {
			t.Errorf("%s: %v", c.addr, got)
		}
	}
}
