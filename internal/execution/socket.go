//go:build darwin || linux

package execution

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/ryanhelms/harness-router/internal/spi"
)

const localID = "harness-router-execution"
const localTimeout = 3 * time.Second
const maxFrame = 16384

var challenge = regexp.MustCompile("^[0-9a-f]{32,64}$")
var refused = errors.New("local execution authority unavailable")

type LocalOptions struct {
	Socket, Profile string
	Locked          bool
}

type locator struct {
	DeploymentID    string `json:"deploymentId"`
	Provider        string `json:"provider"`
	ContractVersion string `json:"contractVersion"`
}

type wireRequest struct {
	SPI          string          `json:"spi"`
	ID           string          `json:"id"`
	DeploymentID string          `json:"deploymentId"`
	Contract     string          `json:"contract"`
	Op           string          `json:"op"`
	Params       json.RawMessage `json:"params"`
}

type wireResponse struct {
	locator
	SPI    string          `json:"spi"`
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *spi.WireError  `json:"error,omitempty"`
}

type readiness struct {
	Ready        bool   `json:"ready"`
	Reason       string `json:"reason"`
	DeploymentID string `json:"deploymentId"`
}

func nonce() (string, error) {
	var id [32]byte
	_, err := rand.Read(id[:])
	return hex.EncodeToString(id[:]), err
}

func privatePath(path string, mode os.FileMode) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path {
		return false
	}
	f, err := os.Lstat(path)
	if err != nil || f.Mode() != mode {
		return false
	}
	stat, ok := f.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && (f.IsDir() || stat.Nlink == 1)
}

func privateParent(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && privatePath(filepath.Dir(path), os.ModeDir|0700)
}

func peer(c *net.UnixConn) (int, error) {
	sc, err := c.SyscallConn()
	if err != nil {
		return 0, refused
	}
	var uid, pid int
	var failure error
	err = sc.Control(func(fd uintptr) { uid, pid, failure = credentials(int(fd)) })
	if err != nil || failure != nil || uid != os.Geteuid() || pid <= 0 {
		return 0, refused
	}
	return pid, nil
}

func readFrame(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxFrame+1))
	if err != nil || len(b) < 3 || len(b) > maxFrame || b[len(b)-1] != 10 || bytes.ContainsAny(b[:len(b)-1], "\r\n") || !utf8.Valid(b) {
		return nil, refused
	}
	// Bound nesting before recursive exact-shape validation.
	d := json.NewDecoder(bytes.NewReader(b))
	depth := 0
	for {
		tok, e := d.Token()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, refused
		}
		switch tok {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth > 12 {
			return nil, refused
		}
	}
	return b[:len(b)-1], nil
}

func writeFrame(w io.Writer, b []byte) error {
	if len(b) >= maxFrame {
		return refused
	}
	n, err := w.Write(append(b, 10))
	if err != nil || n != len(b)+1 {
		return refused
	}
	return nil
}

func unlinkOwned(path string, created os.FileInfo) {
	if f, e := os.Lstat(path); e == nil && os.SameFile(f, created) {
		os.Remove(path)
	}
}

type localHost struct {
	locator
	active *activeHost
}

type clientIdentity struct {
	PID       int
	Challenge string
}

type clientKey struct{}

func (h *localHost) handle(ctx context.Context, c *net.UnixConn) {
	defer c.Close()
	deadline := time.Now().Add(localTimeout)
	if c.SetDeadline(deadline) != nil {
		return
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	pid, err := peer(c)
	if err != nil {
		return
	}
	b, err := readFrame(c)
	var req wireRequest
	if err != nil || !parse(b, &req) || !challenge.MatchString(req.ID) || req.SPI != spi.Version || req.Contract != Contract || req.DeploymentID != h.DeploymentID {
		return
	}
	ctx = context.WithValue(ctx, clientKey{}, clientIdentity{pid, req.ID})
	out := wireResponse{locator: h.locator, SPI: spi.Version, ID: req.ID}
	if req.Op == "spi.ping" {
		if !parse(req.Params, &struct{}{}) {
			return
		}
		status := readiness{false, "locked", h.DeploymentID}
		if h.active != nil && h.active.ready(ctx) {
			status.Ready, status.Reason = true, "ready"
		}
		out.Result, err = json.Marshal(status)
		if err != nil {
			return
		}
	} else if h.active == nil || !h.active.bound(ctx) {
		_, out.Error = denied(spi.ErrUnavailable)
	} else {
		out.Result, out.Error = h.active.p.Call(ctx, req.Op, req.Params)
	}
	out.OK = out.Error == nil
	encoded, err := json.Marshal(out)
	if err == nil && ctx.Err() == nil {
		_ = writeFrame(c, encoded)
	}
}

// ServeLocal runs a foreground host. It never replaces an existing socket
// or profile. Locked startup has no dependency on a store or external agent.
func ServeLocal(ctx context.Context, opts LocalOptions) error {
	path := opts.Socket
	if !privateParent(path) || opts.Locked != (opts.Profile == "") {
		return refused
	}
	id, err := nonce()
	if err != nil {
		return refused
	}
	h := localHost{locator: locator{id, localID, "0.1.0"}}
	if !opts.Locked {
		h.active, err = openActive(opts.Profile, id)
		if err != nil {
			return refused
		}
		defer h.active.p.Close()
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return refused
	}
	l.SetUnlinkOnClose(false)
	defer l.Close()
	fi, err := os.Lstat(path)
	if err != nil {
		return refused
	}
	defer unlinkOwned(path, fi)
	if os.Chmod(path, 0600) != nil || !privatePath(path, os.ModeSocket|0600) {
		return refused
	}
	name := path + ".json"
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return refused
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return refused
	}
	defer unlinkOwned(name, info)
	err = json.NewEncoder(f).Encode(h.locator)
	if closeErr := f.Close(); err != nil || closeErr != nil || !privatePath(name, 0600) {
		return refused
	}
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return refused
		}
		if !privateParent(path) || !privatePath(path, os.ModeSocket|0600) || !privatePath(name, 0600) {
			c.Close()
			return refused
		}
		h.handle(ctx, c)
	}
}
