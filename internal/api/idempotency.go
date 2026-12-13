package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/minhtri2710/munsu/internal/proc"
	"github.com/minhtri2710/munsu/internal/store"
	"github.com/minhtri2710/munsu/internal/task"
)

const (
	// bodyLimit is the most bytes of a request body.
	bodyLimit = 64 << 10
	keyMax    = 255
	// receiptTTL and receiptCap bound the receipts kept: a key is answered from its receipt for a
	// day, and the newest receiptCap receipts are kept. A claim is never dropped for its age, and
	// at most receiptCap claims are kept, so a key whose outcome is unknown never runs again.
	receiptTTL = 24 * time.Hour
	receiptCap = 512
	// receiptsMax bounds the receipts file read: receiptCap receipts and claims of bodies far
	// under 2 KiB.
	receiptsMax = 4 << 20
)

const (
	opStart = "start"
	opStop  = "stop"
)

var errUnresolved = errors.New("too many Idempotency-Keys are unresolved")

// receipt is the answer to a mutation sent with an Idempotency-Key, kept so a retry with the
// same key and request gets it again without running the mutation twice. One with Status 0 is
// a claim: Owner is the process and Serve the ledger that run its request, and Op, Task and UUID, once set, say that
// its start or stop of that task is running or ran.
type receipt struct {
	Key         string      `yaml:"key"`
	Fingerprint string      `yaml:"fingerprint"`
	At          time.Time   `yaml:"at"`
	Status      int         `yaml:"status,omitempty"`
	Location    string      `yaml:"location,omitempty"`
	Body        string      `yaml:"body,omitempty"`
	Owner       *proc.Ident `yaml:"owner,omitempty"`
	Serve       string      `yaml:"serve,omitempty"`
	Op          string      `yaml:"op,omitempty"`
	Task        string      `yaml:"task,omitempty"`
	UUID        string      `yaml:"uuid,omitempty"`
}

type receipts struct {
	Receipts []receipt `yaml:"receipts"`
}

// ledger keeps a home's receipts and claims in store.Home.APIReceipts and the keys whose request
// runs in this process. Each read and write of the file holds store.Home.APILock, so serves of
// one home lose no receipt and never run one key twice; no lock is held while a request runs.
type ledger struct {
	mu      sync.Mutex
	home    store.Home
	running map[string]bool
	// self is this serve's process, read once, and serve names this ledger in it; probe reads a
	// claim owner's process.
	self  proc.Ident
	serve string
	probe func(int) (proc.Ident, error)
	write func(string, any) error
}

func newLedger(home store.Home) *ledger {
	return &ledger{home: home, running: map[string]bool{}, serve: task.NewUUID(), probe: proc.Probe, write: store.WriteYAML}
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

// prune drops the receipts older than receiptTTL at now, then keeps the newest receiptCap; it
// keeps every claim.
func prune(rs []receipt, now time.Time) []receipt {
	rs = slices.DeleteFunc(rs, func(r receipt) bool { return r.Status != 0 && now.Sub(r.At) >= receiptTTL })
	slices.SortStableFunc(rs, func(a, b receipt) int { return a.At.Compare(b.At) })
	drop := len(rs) - claims(rs) - receiptCap
	return slices.DeleteFunc(rs, func(r receipt) bool {
		if r.Status != 0 && drop > 0 {
			drop--
			return true
		}
		return false
	})
}

func claims(rs []receipt) int {
	n := 0
	for _, r := range rs {
		if r.Status == 0 {
			n++
		}
	}
	return n
}

func (l *ledger) read(now time.Time) ([]receipt, error) {
	var rs receipts
	if err := store.ReadYAML(l.home.APIReceipts(), receiptsMax, &rs); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return prune(rs.Receipts, now), nil
}

// change runs f on the receipts under the flock and writes what it returns, unless that is nil.
// The caller holds l.mu.
func (l *ledger) change(now time.Time, f func([]receipt) ([]receipt, error)) error {
	return l.locked(func() error {
		rs, err := l.read(now)
		if err != nil {
			return err
		}
		if rs, err = f(rs); err != nil || rs == nil {
			return err
		}
		return l.write(l.home.APIReceipts(), receipts{rs})
	})
}

func index(rs []receipt, key string) int {
	return slices.IndexFunc(rs, func(r receipt) bool { return r.Key == key })
}

// mine is whether r is the claim of this serve's run of its key.
func (l *ledger) mine(r receipt) bool {
	return r.Status == 0 && r.Serve == l.serve
}

// claim finds key's receipt or claim, or claims key for fp when it has neither. A claim whose
// run is alive, here or in another serve, is running; one whose run ended before its mutation
// began is taken over. A claim whose mutation ran with no receipt is returned for the caller to
// settle.
func (l *ledger) claim(key, fp string, now time.Time) (r *receipt, running bool, err error) {
	l.mu.Lock()
	if l.running[key] {
		l.mu.Unlock()
		return nil, true, nil
	}
	if l.self.PID == 0 {
		if l.self, err = l.probe(os.Getpid()); err != nil {
			l.mu.Unlock()
			return nil, false, err
		}
	}
	self := l.self
	err = l.change(now, func(rs []receipt) ([]receipt, error) {
		if i := index(rs, key); i >= 0 {
			r = &rs[i]
			return nil, nil
		}
		if claims(rs) >= receiptCap {
			return nil, errUnresolved
		}
		return append(rs, receipt{Key: key, Fingerprint: fp, At: now, Owner: &self, Serve: l.serve}), nil
	})
	if err == nil && r == nil {
		l.running[key] = true
	}
	l.mu.Unlock()
	if err != nil || r == nil || r.Status != 0 || r.Fingerprint != fp {
		return r, false, err
	}
	if alive, err := l.alive(*r); err != nil || alive {
		return nil, alive, err
	}
	if r.Op != "" {
		return r, false, nil
	}
	// Its serve ended before the mutation began, so nothing ran: run it here, unless another
	// request took the claim over first.
	l.mu.Lock()
	defer l.mu.Unlock()
	taken := false
	err = l.change(now, func(rs []receipt) ([]receipt, error) {
		i := index(rs, key)
		if i < 0 || rs[i].Status != 0 || rs[i].Op != "" || !rs[i].At.Equal(r.At) {
			return nil, nil
		}
		rs[i].Owner, rs[i].Serve, rs[i].At, taken = &self, l.serve, now, true
		return rs, nil
	})
	if err == nil && taken {
		l.running[key] = true
	}
	return nil, !taken, err
}

// alive is whether the serve that owns claim r still runs its request.
func (l *ledger) alive(r receipt) (bool, error) {
	if r.Owner == nil {
		return false, nil
	}
	if l.mine(r) {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.running[r.Key], nil
	}
	// Another serve in this process: it may still run it.
	if r.Owner.PID == l.self.PID && r.Owner.SameStart(l.self) {
		return true, nil
	}
	id, err := l.probe(r.Owner.PID)
	if errors.Is(err, proc.ErrNoProcess) {
		return false, nil
	}
	return err == nil && !id.Defunct && id.SameStart(*r.Owner), err
}

// begin records on key's claim that its op of task id, uuid, is about to run.
func (l *ledger) begin(key, op, id, uuid string, now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.change(now, func(rs []receipt) ([]receipt, error) {
		i := index(rs, key)
		if i < 0 || !l.mine(rs[i]) {
			return nil, fmt.Errorf("the claim of Idempotency-Key %q is no longer this serve's", key)
		}
		rs[i].Op, rs[i].Task, rs[i].UUID = op, id, uuid
		return rs, nil
	})
}

// settle ends this serve's run of key: r becomes its receipt, or with r nil, as nothing ran, the
// claim is dropped.
func (l *ledger) settle(key string, r *receipt, now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.running, key)
	return l.change(now, func(rs []receipt) ([]receipt, error) {
		i := index(rs, key)
		if i < 0 || !l.mine(rs[i]) {
			return nil, fmt.Errorf("the claim of Idempotency-Key %q is no longer this serve's", key)
		}
		if r == nil {
			return slices.Delete(rs, i, i+1), nil
		}
		rs[i] = *r
		return rs, nil
	})
}

// resolve makes r the receipt of claim c, unless another request settled it first.
func (l *ledger) resolve(c, r receipt) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.change(r.At, func(rs []receipt) ([]receipt, error) {
		i := index(rs, c.Key)
		if i < 0 || rs[i].Status != 0 || !rs[i].At.Equal(c.At) {
			return nil, nil
		}
		rs[i] = r
		return rs, nil
	})
}

// release forgets that key runs here, leaving its claim for a retry to settle.
func (l *ledger) release(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.running, key)
}

// reconcile is the receipt of claim c, whose mutation ran and whose serve ended or failed before
// keeping one, when the task it named by UUID shows the outcome: the started task live, stopped
// or queued, or the stopped task's record with its stop applied. It is nil when the outcome cannot be proven, so the
// request must not run again.
func (s *server) reconcile(c receipt) *receipt {
	e := task.Env{Home: s.home}
	r := receipt{Key: c.Key, Fingerprint: c.Fingerprint, At: s.now()}
	var v taskView
	switch c.Op {
	case opStart:
		r.Status, r.Location = http.StatusCreated, "/v1/tasks/"+c.Task
		if t, err := task.Load(e, c.Task); err == nil && t.UUID == c.UUID {
			v = view(t, "live")
		} else if rec, _ := task.StoppedAs(e, c.Task, c.UUID); rec != nil {
			v = view(rec.Task, "stopped")
		} else if qs, _ := task.QueueRecords(s.home); slices.ContainsFunc(qs, func(q task.QueueRecord) bool { return q.ID == c.Task && q.UUID == c.UUID }) {
			q := qs[slices.IndexFunc(qs, func(q task.QueueRecord) bool { return q.UUID == c.UUID })]
			r.Status, r.Location = http.StatusAccepted, ""
			v = taskView{ID: q.ID, UUID: q.UUID, Project: q.Project, Layout: q.Layout, Host: q.Host, State: "queued"}
		}
	case opStop:
		r.Status = http.StatusOK
		if rec, _ := task.StoppedAs(e, c.Task, c.UUID); rec != nil && rec.StopApplied() {
			v = view(rec.Task, "stopped")
		}
	}
	if v.UUID == "" {
		return nil
	}
	b, _ := json.Marshal(v)
	r.Body = string(b) + "\n"
	return &r
}

// recorder holds a keyed request's response until its receipt is kept, so no success is sent
// that a retry could not get again; op is set once its mutation is about to run.
type recorder struct {
	http.ResponseWriter
	key    string
	status int
	body   bytes.Buffer
	op     string
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(p)
}

// ran records that the request w answers is about to run its op on task id, uuid; with an
// Idempotency-Key that is kept on its claim first, and a failure to keep it is answered here,
// with nothing run.
func (s *server) ran(w http.ResponseWriter, op, id, uuid string) bool {
	rec, ok := w.(*recorder)
	if !ok {
		return true
	}
	if err := s.receipts.begin(rec.key, op, id, uuid, s.now()); err != nil {
		s.log.Print(err)
		fail(w, http.StatusInternalServerError, "idempotency receipts could not be written; see munsu serve logs", nil)
		return false
	}
	rec.op = op
	return true
}

func replay(w http.ResponseWriter, kept *receipt) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Idempotent-Replayed", "true")
	if kept.Location != "" {
		w.Header().Set("Location", kept.Location)
	}
	w.WriteHeader(kept.Status)
	io.WriteString(w, kept.Body)
}

// idempotent runs next once per Idempotency-Key: a retry with the key and the same request
// gets the first answer again, and the key with another request is refused. Only an answer
// after the mutation ran, a success or a server failure, is kept, and it is kept before it is
// sent; a request refused before or by the mutation changed nothing, so its retry runs again.
// A retry whose first run ended with no receipt gets the outcome its task proves, or an
// indeterminate refusal. A request without the header runs as it is.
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
		kept, running, err := s.receipts.claim(key, fp, s.now())
		switch {
		case errors.Is(err, errUnresolved):
			fail(w, http.StatusServiceUnavailable, "too many Idempotency-Keys are unresolved in api-receipts.yaml; read their tasks, then remove their entries", nil)
			return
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
		case kept != nil && kept.Status == 0:
			c := *kept
			if kept = s.reconcile(c); kept == nil {
				fail(w, http.StatusConflict, fmt.Sprintf("the outcome of this Idempotency-Key's %s of task %s (uuid %s) is indeterminate: it ran, but serve ended before keeping its answer; read the task, and use a new key for a new request", c.Op, c.Task, c.UUID), nil)
				return
			}
			if err := s.receipts.resolve(c, *kept); err != nil {
				s.log.Printf("idempotency receipt not kept: %v", err)
			}
		}
		if kept != nil {
			replay(w, kept)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := &recorder{ResponseWriter: w, key: key}
		settled := false
		defer func() {
			if !settled {
				s.receipts.release(key)
			}
		}()
		next(rec, r)
		var keep *receipt
		if rec.op != "" && (rec.status < 400 || rec.status >= 500) {
			keep = &receipt{Key: key, Fingerprint: fp, At: s.now(), Status: rec.status, Location: rec.Header().Get("Location"), Body: rec.body.String()}
		}
		err = s.receipts.settle(key, keep, s.now())
		settled = true
		if err != nil {
			s.log.Printf("idempotency receipt not kept: %v", err)
			if keep != nil {
				w.Header().Del("Location")
				fail(w, http.StatusInternalServerError, "the operation ran, but its answer could not be kept, so its outcome is indeterminate; read the task, and see munsu serve logs", nil)
				return
			}
		}
		w.WriteHeader(rec.status)
		w.Write(rec.body.Bytes())
	}
}
