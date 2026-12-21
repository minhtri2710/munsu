// Package device pairs browsers on the LAN with munsu serve: one-time pairing codes, a token per
// paired device kept in the home only as its SHA-256, and serve's self-signed TLS certificate.
// The CLI and the workbench share it; it knows nothing of either.
package device

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/minhtri2710/munsu/internal/store"
)

// Device is a paired device as munsu shows it; its token and the token's hash are never part of it.
type Device struct {
	ID       string    `json:"id" yaml:"id"`
	Name     string    `json:"name" yaml:"name"`
	Created  time.Time `json:"created" yaml:"created"`
	LastSeen time.Time `json:"last_seen" yaml:"last_seen"`
}

type record struct {
	Device `yaml:",inline"`
	Hash   string `yaml:"hash"`
}

type file struct {
	Devices []record `yaml:"devices"`
}

// ErrNoDevice is a revoke of an id no paired device has.
var ErrNoDevice = errors.New("no such device")

// ErrToken is a device token no paired device holds.
var ErrToken = errors.New("not a paired device's token")

// seenEvery is how stale a device's last-seen may get before a request writes it again.
const seenEvery = time.Minute

const maxFile = 1 << 20

// Store is the home's devices.yaml. Check reads the file again whenever its stamp moved, so a
// revoke by another process takes effect on the next request.
type Store struct {
	home store.Home
	now  func() time.Time

	mu    sync.Mutex
	stamp store.Stamp
	recs  []record
}

func NewStore(h store.Home) *Store { return &Store{home: h, now: time.Now} }

func hashOf(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func read(path string) ([]record, error) {
	var f file
	err := store.ReadYAML(path, maxFile, &f)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, io.EOF) {
		return nil, nil
	}
	return f.Devices, err
}

// cached is the file's records, read again whenever its stamp moved or has not yet settled;
// s.mu is held. A stat before the read can only make the cache newer than its stamp, and an
// unsettled stamp is not remembered so two writes within one timestamp tick never serve a
// stale device list (for example, a revoked token).
func (s *Store) cached() ([]record, error) {
	now := s.now()
	fi, err := os.Lstat(s.home.Devices())
	if errors.Is(err, fs.ErrNotExist) {
		s.stamp, s.recs = store.Stamp{}, nil
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	st := store.StampOf(fi)
	if s.stamp != (store.Stamp{}) && st == s.stamp {
		return s.recs, nil
	}
	recs, err := read(s.home.Devices())
	if err != nil {
		return nil, err
	}
	if st.Settled(now) {
		s.stamp, s.recs = st, recs
	} else {
		s.stamp, s.recs = store.Stamp{}, nil
	}
	return recs, nil
}

// Check returns the device whose token this is, and writes its last-seen when that is over a
// minute old. A file that does not read admits no one.
func (s *Store) Check(token string) (Device, error) {
	if token == "" {
		return Device{}, ErrToken
	}
	want := []byte(hashOf(token))
	s.mu.Lock()
	recs, err := s.cached()
	var found *record
	for i := range recs {
		if subtle.ConstantTimeCompare([]byte(recs[i].Hash), want) == 1 {
			found = &recs[i]
		}
	}
	var d Device
	if found != nil {
		d = found.Device
	}
	s.mu.Unlock()
	if err != nil {
		return Device{}, err
	}
	if found == nil {
		return Device{}, ErrToken
	}
	if now := s.now(); now.Sub(d.LastSeen) >= seenEvery {
		d.LastSeen = now
		err = s.modify(func(recs []record) ([]record, error) {
			for i := range recs {
				if recs[i].ID == d.ID {
					recs[i].LastSeen = now
				}
			}
			return recs, nil
		})
	}
	return d, err
}

// Known reports whether id is still a paired device, without touching its last-seen.
func (s *Store) Known(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := s.cached()
	return err == nil && slices.ContainsFunc(recs, func(r record) bool { return r.ID == id })
}

// List is every paired device, oldest first.
func (s *Store) List() ([]Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := s.cached()
	out := make([]Device, len(recs))
	for i, r := range recs {
		out[i] = r.Device
	}
	return out, err
}

// Add pairs a device named name and returns it with its token, which only the device keeps.
func (s *Store) Add(name string) (Device, string, error) {
	var id [6]byte
	rand.Read(id[:])
	now := s.now()
	token := rand.Text()
	d := Device{ID: hex.EncodeToString(id[:]), Name: CleanName(name), Created: now, LastSeen: now}
	err := s.modify(func(recs []record) ([]record, error) {
		return append(recs, record{Device: d, Hash: hashOf(token)}), nil
	})
	if err != nil {
		return Device{}, "", err
	}
	return d, token, nil
}

// Revoke unpairs id; its token is refused from the next request on.
func (s *Store) Revoke(id string) error {
	return s.modify(func(recs []record) ([]record, error) {
		i := slices.IndexFunc(recs, func(r record) bool { return r.ID == id })
		if i < 0 {
			return nil, ErrNoDevice
		}
		return slices.Delete(recs, i, i+1), nil
	})
}

// modify rewrites devices.yaml whole under devices.lock from what it holds now.
func (s *Store) modify(fn func([]record) ([]record, error)) error {
	if err := os.MkdirAll(s.home.Root, 0o700); err != nil {
		return err
	}
	l, err := store.LockFile(syscall.LOCK_EX, func() (*os.File, error) {
		return os.OpenFile(s.home.DevicesLock(), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	})
	if err != nil {
		return err
	}
	defer store.Unflock(l)
	recs, err := read(s.home.Devices())
	if err != nil {
		return err
	}
	if recs, err = fn(recs); err != nil {
		return err
	}
	if err := store.WriteYAML(s.home.Devices(), file{Devices: recs}); err != nil {
		return err
	}
	s.mu.Lock()
	s.stamp, s.recs = store.Stamp{}, nil
	s.mu.Unlock()
	return nil
}

// CleanName is a device name as munsu keeps it: printable, one line, at most 48 runes, "device"
// when nothing is left.
func CleanName(name string) string {
	name = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, name)), " ")
	if rs := []rune(name); len(rs) > 48 {
		name = string(rs[:48])
	}
	if name == "" {
		return "device"
	}
	return name
}

// Loopback reports whether a request's RemoteAddr is a loopback address.
func Loopback(remoteAddr string) bool {
	ap, err := netip.ParseAddrPort(remoteAddr)
	return err == nil && ap.Addr().Unmap().IsLoopback()
}

// Source is the throttling key of a RemoteAddr: its IP.
func Source(remoteAddr string) string {
	if ap, err := netip.ParseAddrPort(remoteAddr); err == nil {
		return ap.Addr().Unmap().String()
	}
	return remoteAddr
}
