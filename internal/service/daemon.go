// Package service owns daemon discovery, lifetime and OS service integration.
package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Helms-AI/harness-router/internal/buildinfo"
	"github.com/Helms-AI/harness-router/internal/config"
)

// A fixed loopback listener is the cross-account lock. The per-home kernel
// lock additionally serializes runtime.json publication and stale recovery.
const rendezvous = "127.0.0.1:47239"

type Runtime struct {
	AdapterPort int                 `json:"adapter_port"`
	PID         int                 `json:"pid"`
	URL         string              `json:"url"`
	Host        string              `json:"host"`
	Port        int                 `json:"port"`
	StartedAt   time.Time           `json:"started_at"`
	Version     string              `json:"version"`
	Build       *buildinfo.Identity `json:"build,omitempty"`
}

// AdapterURL is stable across restarts even when the inference listener moves.
func (rt Runtime) AdapterURL() string {
	if rt.AdapterPort > 0 {
		return "http://127.0.0.1:" + strconv.Itoa(rt.AdapterPort)
	}
	return "http://" + rendezvous
}

type Lease struct {
	handler   atomic.Pointer[http.Handler]
	machine   net.Listener
	closeOnce sync.Once
	closeErr  error
	Listener  net.Listener
	runtime   Runtime
	discover  *http.Server
	lock      *os.File
	home      string
	secret    string
}

func endpoint(rt Runtime) string { return "http://127.0.0.1:" + strconv.Itoa(rt.Port) }
func signed(token, challenge string, rt Runtime) string {
	mac := hmac.New(sha256.New, []byte(token))
	b, _ := json.Marshal(rt)
	mac.Write([]byte("harness-router/health/v1\n"))
	mac.Write([]byte(challenge))
	mac.Write(b)
	return hex.EncodeToString(mac.Sum(nil))
}

// SetHandler exposes only harness-prefixed routes on the fixed listener. Both
// listeners run exactly the same ingress authentication and Host validation.
func (l *Lease) SetHandler(handler http.Handler) { l.handler.Store(&handler) }

func (l *Lease) Health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if q := r.URL.Query().Get("challenge"); len(q) == 64 {
		proof := l.runtime
		if r.URL.Query().Get("capabilities") != "1" {
			proof.Build = nil
		}
		w.Header().Set("X-Router-Proof", signed(l.secret, q, proof))
	}
	_ = json.NewEncoder(w).Encode(l.runtime)
}
func (l *Lease) Close() error {
	l.closeOnce.Do(func() {
		// Close the raw listener even if Serve's goroutine has not registered it
		// with http.Server yet. The kernel port must be free before releasing
		// daemon.lock, otherwise an immediate restart can discover a dead owner.
		if l.Listener != nil {
			_ = l.Listener.Close()
		}
		if l.machine != nil {
			_ = l.machine.Close()
		}
		if l.discover != nil {
			_ = l.discover.Close()
		}
		// Preserve the lock inode: a waiter can already hold a descriptor to it.
		if l.lock != nil {
			if err := os.Remove(filepath.Join(l.home, "runtime.json")); err != nil && !os.IsNotExist(err) {
				l.closeErr = err
			}
			l.closeErr = errors.Join(l.closeErr, l.lock.Close())
		}
	})
	return l.closeErr
}
func client() *http.Client {
	return &http.Client{Timeout: 350 * time.Millisecond, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func health(ctx context.Context, rt Runtime) (Runtime, error) {
	if rt.PID <= 0 || rt.Port <= 0 || rt.Port > 65535 || rt.Host != "127.0.0.1" {
		return Runtime{}, errors.New("invalid runtime metadata")
	}
	q := config.Random()
	req, _ := http.NewRequestWithContext(ctx, "GET", endpoint(rt)+"/health?capabilities=1&challenge="+q, nil)
	resp, err := client().Do(req)
	if err != nil {
		return Runtime{}, err
	}
	defer resp.Body.Close()
	var server Runtime
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&server) != nil || server.PID != rt.PID || server.Port != rt.Port || server.Host != rt.Host || server.URL != publicURL(rt.Port) || config.Token() == "" || !hmac.Equal([]byte(resp.Header.Get("X-Router-Proof")), []byte(signed(config.Token(), q, server))) {
		return Runtime{}, errors.New("daemon identity or account token does not match")
	}
	return server, nil
}
func lockHeld(home string) bool {
	f, err := os.OpenFile(filepath.Join(home, "daemon.lock"), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	available, err := tryLock(f)
	return err == nil && !available
}

func statusAt(ctx context.Context, home, addr string) (Runtime, error) {
	if b, err := os.ReadFile(filepath.Join(home, "runtime.json")); err == nil && lockHeld(home) {
		var rt Runtime
		if json.Unmarshal(b, &rt) == nil {
			if healthy, err := health(ctx, rt); err == nil {
				return healthy, nil
			}
		}
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/instance", nil)
	resp, err := client().Do(req)
	if err != nil {
		return Runtime{}, fmt.Errorf("daemon unavailable: %w", err)
	}
	defer resp.Body.Close()
	var rt Runtime
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&rt) != nil {
		return rt, errors.New("machine coordination port occupied by another application")
	}
	return health(ctx, rt)
}
func Status(ctx context.Context, home string) (Runtime, error) {
	return statusAt(ctx, home, rendezvous)
}
func wait(ctx context.Context, home, addr string, limit time.Duration) (Runtime, error) {
	end, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var last error
	for {
		rt, err := statusAt(end, home, addr)
		if err == nil {
			return rt, nil
		}
		last = err
		select {
		case <-end.Done():
			return Runtime{}, fmt.Errorf("could not reuse daemon: %w", last)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Runtime discovery is transient and protected by the live kernel lock. Rename
// publishes the complete document; a dead process never needs its metadata.
func publishRuntime(home string, b []byte) error {
	f, e := os.CreateTemp(home, ".runtime-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(b)
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	return os.Rename(f.Name(), filepath.Join(home, "runtime.json"))
}
func publicURL(port int) string {
	if port == 80 {
		return "http://harness-router.localhost"
	}
	return "http://harness-router.localhost:" + strconv.Itoa(port)
}
func Acquire(ctx context.Context, home, version string, port80 bool) (*Lease, Runtime, error) {
	return acquire(ctx, home, version, port80, rendezvous)
}
func acquire(ctx context.Context, home, version string, port80 bool, addr string) (*Lease, Runtime, error) {
	var rt Runtime
	if config.Token() == "" {
		return nil, rt, errors.New("HARNESS_ROUTER_TOKEN is required")
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		return nil, rt, err
	}
	f, err := os.OpenFile(filepath.Join(home, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, rt, err
	}
	ok, err := tryLock(f)
	if err != nil || !ok {
		f.Close()
		if err != nil {
			return nil, rt, err
		}
		rt, err = wait(ctx, home, addr, 3*time.Second)
		return nil, rt, err
	}
	machine, err := net.Listen("tcp4", addr)
	if err != nil {
		f.Close()
		rt, err = wait(ctx, home, addr, 3*time.Second)
		return nil, rt, err
	}
	l := &Lease{home: home, lock: f, machine: machine, secret: config.Token()}
	defer func() {
		if l.Listener == nil {
			machine.Close()
			f.Close()
		}
	}()
	listener, err := activated()
	if err != nil {
		return nil, rt, err
	}
	if listener == nil && port80 {
		listener, _ = net.Listen("tcp4", "127.0.0.1:80")
	}
	if listener == nil {
		listener, err = net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, rt, err
		}
	}
	tcp, ok := listener.Addr().(*net.TCPAddr)
	if !ok || tcp.IP.String() != "127.0.0.1" {
		listener.Close()
		return nil, rt, errors.New("activated listener must bind only 127.0.0.1")
	}
	rt = Runtime{AdapterPort: machine.Addr().(*net.TCPAddr).Port, PID: os.Getpid(), URL: publicURL(tcp.Port), Host: "127.0.0.1", Port: tcp.Port, StartedAt: time.Now().UTC(), Version: version}
	identity := buildinfo.Current()
	rt.Build = &identity
	data, err := json.MarshalIndent(rt, "", "  ")
	if err == nil {
		err = publishRuntime(home, data)
	}
	if err != nil {
		listener.Close()
		return nil, Runtime{}, err
	}
	l.Listener = listener
	l.runtime = rt
	l.discover = &http.Server{ReadHeaderTimeout: 8 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/h/") {
			if h := l.handler.Load(); h != nil {
				(*h).ServeHTTP(w, r)
			} else {
				http.Error(w, "starting", http.StatusServiceUnavailable)
			}
			return
		}
		if r.Method == "GET" && r.URL.Path == "/dashboard" && r.Host == machine.Addr().String() {
			http.Redirect(w, r, rt.URL+"/", http.StatusTemporaryRedirect)
			return
		}
		if r.Method != "GET" || r.URL.Path != "/instance" || r.Host != machine.Addr().String() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rt)
	})}
	go l.discover.Serve(machine)
	return l, rt, nil
}
func Start(ctx context.Context, home, exe string) (Runtime, error) {
	if rt, err := Status(ctx, home); err == nil {
		return rt, nil
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		return Runtime{}, err
	}
	log, err := os.OpenFile(filepath.Join(home, "daemon.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return Runtime{}, err
	}
	defer log.Close()
	cmd := exec.Command(exe, "serve")
	cmd.Env = append(os.Environ(), "HARNESS_ROUTER_HOME="+home)
	cmd.Stdout = log
	cmd.Stderr = log
	detachProcess(cmd)
	if err = cmd.Start(); err != nil {
		return Runtime{}, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	waitCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for {
		if rt, e := Status(waitCtx, home); e == nil {
			return rt, nil
		}
		select {
		case err := <-exited:
			if rt, e := Status(ctx, home); e == nil {
				return rt, nil
			}
			return Runtime{}, fmt.Errorf("daemon exited (%v); see %s", err, log.Name())
		case <-waitCtx.Done():
			return Runtime{}, fmt.Errorf("startup deadline exceeded; see %s", log.Name())
		case <-time.After(15 * time.Millisecond):
		}
	}
}
