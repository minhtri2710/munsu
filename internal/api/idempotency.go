package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/store"
)

const (
	// bodyLimit is the most bytes of a request body.
	bodyLimit = 64 << 10
	keyMax    = 255
	// receiptTTL and receiptCap bound the receipts kept: a key is answered from its receipt for a
	// day, and the newest receiptCap receipts are kept.
	receiptTTL = 24 * time.Hour
	receiptCap = 512
	// receiptsMax bounds the receipts file read: receiptCap receipts of bodies far under 2 KiB.
	receiptsMax = 2 << 20
)

// receipt is the answer to a mutation sent with an Idempotency-Key, kept so a retry with the
// same key and request gets it again without running the mutation twice.
type receipt struct {
	Key         string    `yaml:"key"`
	Fingerprint string    `yaml:"fingerprint"`
	At          time.Time `yaml:"at"`
	Status      int       `yaml:"status"`
	Location    string    `yaml:"location,omitempty"`
	Body        string    `yaml:"body"`
}

type receipts struct {
	Receipts []receipt `yaml:"receipts"`
}

// ledger keeps a home's receipts in store.Home.APIReceipts and the keys whose request is
// running in this process. Each read and write of the file holds store.Home.APILock, so two
// serves of one home lose no receipt.
type ledger struct {
	mu      sync.Mutex
	home    store.Home
	running map[string]bool
}

// locked runs f under the home's API flock.
func (l *ledger) locked(f func() error) error {
	lk, err := store.LockFile(syscall.LOCK_EX, func() (*os.File, error) {
		return os.OpenFile(l.home.APILock(), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	})
	if err != nil {
		return err
	}
	defer store.Unflock(lk)
	return f()
}

// validKey is whether k is an Idempotency-Key: 1 to keyMax visible ASCII characters.
func validKey(k string) bool {
	return len(k) > 0 && len(k) <= keyMax && !slices.ContainsFunc([]byte(k), func(c byte) bool { return c < 0x21 || c > 0x7e })
}

// fingerprint names a request by its method, path and body, the body as compact JSON with its
// object keys sorted, so a retry that reorders or re-indents the same fields matches. A body
// that is not one JSON value counts as its bytes.
func fingerprint(method, path string, body []byte) string {
	norm := body
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err == nil && d.Decode(new(any)) == io.EOF {
		if b, err := json.Marshal(v); err == nil {
			norm = b
		}
	}
	sum := sha256.Sum256(slices.Concat([]byte(method+"\n"+path+"\n"), norm))
	return hex.EncodeToString(sum[:])
}

// prune drops the receipts older than receiptTTL at now, then keeps the newest receiptCap.
func prune(rs []receipt, now time.Time) []receipt {
	rs = slices.DeleteFunc(rs, func(r receipt) bool { return now.Sub(r.At) >= receiptTTL })
	slices.SortStableFunc(rs, func(a, b receipt) int { return a.At.Compare(b.At) })
	return rs[max(0, len(rs)-receiptCap):]
}

func (l *ledger) read(now time.Time) ([]receipt, error) {
	var rs receipts
	if err := store.ReadYAML(l.home.APIReceipts(), receiptsMax, &rs); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return prune(rs.Receipts, now), nil
}

// claim finds key's receipt, or marks key running when it has none and no request of it runs.
func (l *ledger) claim(key string, now time.Time) (r *receipt, running bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running[key] {
		return nil, true, nil
	}
	err = l.locked(func() error {
		rs, err := l.read(now)
		if i := slices.IndexFunc(rs, func(r receipt) bool { return r.Key == key }); i >= 0 {
			r = &rs[i]
		}
		return err
	})
	if err == nil && r == nil {
		l.running[key] = true
	}
	return r, false, err
}

// settle ends key's run, keeping r as its receipt when r is set.
func (l *ledger) settle(key string, r *receipt) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.running, key)
	if r == nil {
		return nil
	}
	return l.locked(func() error {
		rs, err := l.read(r.At)
		if err != nil {
			return err
		}
		return store.WriteYAML(l.home.APIReceipts(), receipts{prune(append(rs, *r), r.At)})
	})
}

// recorder passes a response through and keeps its status and body, and whether the mutation
// ran, as ran marks.
type recorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
	ran    bool
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	r.body.Write(p)
	return r.ResponseWriter.Write(p)
}

// ran marks that the mutation of the request w answers is about to run, so its answer, once
// it changed or may have changed state, is the key's receipt.
func ran(w http.ResponseWriter) {
	if r, ok := w.(*recorder); ok {
		r.ran = true
	}
}

// idempotent runs next once per Idempotency-Key: a retry with the key and the same request
// gets the first answer again, and the key with another request is refused. Only an answer
// after the mutation ran, a success or a server failure, is kept; a request refused before or
// by the mutation changed nothing, so its retry runs again. A request without the header runs
// as it is.
func (s *server) idempotent(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		values := r.Header.Values("Idempotency-Key")
		if len(values) == 0 {
			next(w, r)
			return
		}
		if len(values) > 1 || !validKey(values[0]) {
			fail(w, http.StatusBadRequest, "Idempotency-Key must be one value of 1 to 255 visible ASCII characters", nil)
			return
		}
		key := values[0]
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bodyLimit))
		if err != nil {
			if errors.As(err, new(*http.MaxBytesError)) {
				fail(w, http.StatusRequestEntityTooLarge, "JSON body exceeds 64 KiB", nil)
			} else {
				fail(w, http.StatusBadRequest, "request body could not be read", nil)
			}
			return
		}
		fp := fingerprint(r.Method, r.URL.Path, body)
		kept, running, err := s.receipts.claim(key, s.now())
		switch {
		case err != nil:
			s.log.Print(err)
			fail(w, http.StatusInternalServerError, "idempotency receipts could not be read; see munsu serve logs", nil)
			return
		case running:
			fail(w, http.StatusConflict, "a request with this Idempotency-Key is still running; retry it after it ends", nil)
			return
		case kept != nil && kept.Fingerprint != fp:
			fail(w, http.StatusConflict, "this Idempotency-Key was used for a different request; use a new key", nil)
			return
		case kept != nil:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Idempotent-Replayed", "true")
			if kept.Location != "" {
				w.Header().Set("Location", kept.Location)
			}
			w.WriteHeader(kept.Status)
			io.WriteString(w, kept.Body)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := &recorder{ResponseWriter: w}
		var keep *receipt
		defer func() {
			if err := s.receipts.settle(key, keep); err != nil {
				s.log.Printf("idempotency receipt not kept: %v", err)
			}
		}()
		next(rec, r)
		if rec.ran && (rec.status < 400 || rec.status >= 500) {
			keep = &receipt{Key: key, Fingerprint: fp, At: s.now(), Status: rec.status, Location: rec.Header().Get("Location"), Body: rec.body.String()}
		}
	}
}
