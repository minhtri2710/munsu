package e2e

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestHTTPAPI(t *testing.T) {
	t.Parallel()
	present(t, "tmux")
	r := newRig(t, "tmux")
	const token = "test-api-token-00000000000000000000"
	const secret = "test-webhook-secret-0000000000000000"
	h := munsuOf(r.home)
	if err := os.Remove(h.Layouts("solo.yaml")); err != nil {
		t.Fatal(err)
	}
	r.write(h.Secrets("api-token"), token+"\n")
	r.write(h.Secrets("webhook-secret"), secret+"\n")
	r.write(h.Config(), read(h.Config())+"\nmax_tasks: 1\n")
	type delivery struct {
		stamp, signature string
		body             []byte
	}
	got := make(chan delivery, 16)
	var attempts atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil || req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" || req.Header.Get("Authorization") != "" {
			t.Errorf("invalid delivery on %s: %v", req.Method, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case got <- delivery{req.Header.Get("X-Munsu-Timestamp"), req.Header.Get("X-Munsu-Signature"), body}:
		default:
			t.Error("too many webhook requests")
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(receiver.Close)

	logPath := r.path("serve.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(r.path("bin", "munsu"), "serve", "--listen", "127.0.0.1:0", "--webhook", receiver.URL)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = r.repo, r.env, logFile, logFile
	err = cmd.Start()
	logFile.Close()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serve exit: %v: %s", err, read(logPath))
			}
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-done
			t.Error("serve did not stop after SIGTERM")
		}
	})
	t.Cleanup(stop)
	var base string
	r.waitFor("HTTP listener", 5*time.Second, func() bool {
		_, log, found := strings.Cut(read(logPath), "listening on ")
		if found {
			base, _, _ = strings.Cut(log, "\n")
		}
		return strings.HasPrefix(base, "http://127.0.0.1:")
	})

	client := &http.Client{Timeout: 20 * time.Second}
	request := func(method, path, body string) (int, []byte, error) {
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		return resp.StatusCode, data, err
	}
	call := func(method, path, body string, code int, tokens ...string) []byte {
		t.Helper()
		status, got, err := request(method, path, body)
		if err != nil || status != code {
			t.Fatalf("%s %s: %d: %s: %v", method, path, status, got, err)
		}
		for _, tok := range tokens {
			if !strings.Contains(string(got), tok) {
				t.Fatalf("%s %s: expected %q in %s", method, path, tok, got)
			}
		}
		return got
	}
	receive := func(uuid, kind, state string) string {
		t.Helper()
		select {
		case d := <-got:
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write(append([]byte(d.stamp+"."), d.body...))
			stamp, err := strconv.ParseInt(d.stamp, 10, 64)
			if err != nil || time.Since(time.Unix(stamp, 0)).Abs() > time.Minute || d.signature != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
				t.Fatalf("invalid signature or timestamp: %+v", d)
			}
			var e struct {
				Version           int
				ID, Type, Subject string
				Time              time.Time
				Data              struct{ UUID, State string }
			}
			if err := json.Unmarshal(d.body, &e); err != nil || e.Version != 1 || e.ID != uuid+":"+kind ||
				e.Type != kind || e.Subject != "task/"+uuid || e.Data.UUID != uuid || e.Data.State != state || e.Time.IsZero() ||
				strings.Contains(string(d.body), "private brief") || strings.Contains(string(d.body), r.repo) {
				t.Fatalf("unexpected %s payload: %s: %v", kind, d.body, err)
			}
			return string(d.body)
		case <-time.After(10 * time.Second):
			t.Fatalf("no %s webhook: %s", kind, read(logPath))
			return ""
		}
	}

	call("GET", "/v1/health", "", 200, `"watcher":"ready","watcher_beat":"`)
	call("POST", "/v1/tasks", `{"id":"from-api","project":"app","brief":"private brief"}`, 409, "--harness")
	call("POST", "/v1/tasks", `{"id":"from-api","project":"app","brief":"private brief","harness":"fake"}`, 201, `"state":"live"`)
	uuid := r.uuid("from-api")
	call("GET", "/v1/tasks", "", 200, uuid)
	call("GET", "/v1/tasks/from-api", "", 200, uuid)
	first := receive(uuid, "task.started", "live")
	if second := receive(uuid, "task.started", "live"); first != second {
		t.Fatal("webhook payload changed on retry")
	}
	queued := call("POST", "/v1/tasks", `{"id":"queued-api","project":"app","brief":"private brief","harness":"fake"}`, 202, `"state":"queued"`)
	var accepted struct{ UUID string }
	if err := json.Unmarshal(queued, &accepted); err != nil || accepted.UUID == "" {
		t.Fatalf("queued response has no UUID: %s: %v", queued, err)
	}
	receive(accepted.UUID, "task.queued", "queued")
	call("GET", "/v1/tasks/queued-api", "", 404, "task not found")
	r.must("queue", "cancel", "queued-api")
	call("POST", "/v1/tasks/from-api/stop", `{"uuid":"wrong-uuid"}`, 409, "UUID")
	call("POST", "/v1/tasks/from-api/stop", `{"uuid":"`+uuid+`"}`, 200, `"state":"stopped"`, uuid)
	call("GET", "/v1/tasks/from-api", "", 200, `"state":"stopped"`, uuid)
	receive(uuid, "task.stopped", "stopped")

	r.must("start", "from-cli", "--harness", "fake", "-m", "no steps")
	uuid = r.uuid("from-cli")
	r.must("stop", "from-cli")
	receive(uuid, "task.started", "live")
	receive(uuid, "task.stopped", "stopped")

	r.plugin()
	r.write(h.Plugins("fake", "hang.start"), "")
	active := make(chan error, 1)
	go func() {
		code, body, err := request("POST", "/v1/tasks", `{"id":"interrupted","project":"app","brief":"no steps","harness":"fake"}`)
		if err == nil && (code != 409 || !strings.Contains(string(body), "interrupted")) {
			err = fmt.Errorf("interrupted start: %d %s", code, body)
		}
		active <- err
	}()
	r.waitFor("start hook running", 5*time.Second, func() bool { return read(h.Plugins("fake", "pid")) != "" })
	stop()
	if err := <-active; err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(h.Tasks("interrupted")); !os.IsNotExist(err) {
		t.Errorf("interrupted start should not leave a task: %v", err)
	}
}
