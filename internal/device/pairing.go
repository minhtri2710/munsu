package device

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"sync"
	"time"
)

// PairTTL is how long a pairing code works.
const PairTTL = 5 * time.Minute

// Throttling: a source with this many failed tries within failWindow is refused until the
// window passes.
const (
	maxFails   = 5
	failWindow = time.Minute
	// maxCodes and maxSources bound memory in Pairing even under repeated mints or failed
	// tries from many distinct sources.
	maxCodes   = 256
	maxSources = 4096
)

var (
	// ErrCode is a pairing code that is wrong, expired or already used; munsu does not say which.
	ErrCode = errors.New("the pairing code is not valid: it is wrong, expired or already used")
	// ErrThrottled is a source that failed too often of late.
	ErrThrottled = errors.New("too many failed pairing tries from this address; wait a minute")
)

// Pairing holds the live one-time pairing codes, in memory only and by their SHA-256.
type Pairing struct {
	ttl time.Duration
	now func() time.Time

	mu    sync.Mutex
	codes map[[32]byte]time.Time // code hash -> expiry
	fails map[string][]time.Time // source -> recent failures
}

// NewPairing returns a Pairing whose codes expire after ttl.
func NewPairing(ttl time.Duration) *Pairing {
	return &Pairing{ttl: ttl, now: time.Now, codes: map[[32]byte]time.Time{}, fails: map[string][]time.Time{}}
}

// Mint makes a code of 130 random bits that works once until it expires.
func (p *Pairing) Mint() (code string, expires time.Time) {
	code = rand.Text()
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.sweep(now)
	for len(p.codes) >= maxCodes {
		var oldest [32]byte
		var oldestExp time.Time
		first := true
		for h, exp := range p.codes {
			if first || exp.Before(oldestExp) {
				oldest, oldestExp, first = h, exp, false
			}
		}
		delete(p.codes, oldest)
	}
	expires = now.Add(p.ttl)
	p.codes[sha256.Sum256([]byte(code))] = expires
	return code, expires
}

// Peek checks code without using it up, for the confirm page a link prefetcher may load.
func (p *Pairing) Peek(code, source string) error { return p.take(code, source, false) }

// Redeem uses code up: of two redeems of one code, only one succeeds.
func (p *Pairing) Redeem(code, source string) error { return p.take(code, source, true) }

func (p *Pairing) take(code, source string, use bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.sweep(now)
	if len(p.fails[source]) >= maxFails {
		return ErrThrottled
	}
	h := sha256.Sum256([]byte(code))
	if _, ok := p.codes[h]; !ok || code == "" {
		if _, exists := p.fails[source]; !exists {
			for len(p.fails) >= maxSources {
				var oldestSrc string
				var oldestTime time.Time
				first := true
				for src, ts := range p.fails {
					last := ts[len(ts)-1]
					if first || last.Before(oldestTime) {
						oldestSrc, oldestTime, first = src, last, false
					}
				}
				delete(p.fails, oldestSrc)
			}
		}
		p.fails[source] = append(p.fails[source], now)
		return ErrCode
	}
	if use {
		delete(p.codes, h)
	}
	return nil
}

// sweep drops expired codes and failures older than the window; p.mu is held.
func (p *Pairing) sweep(now time.Time) {
	for h, exp := range p.codes {
		if !now.Before(exp) {
			delete(p.codes, h)
		}
	}
	for src, ts := range p.fails {
		i := 0
		for i < len(ts) && now.Sub(ts[i]) >= failWindow {
			i++
		}
		if i == len(ts) {
			delete(p.fails, src)
		} else {
			p.fails[src] = ts[i:]
		}
	}
}
