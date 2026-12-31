//go:build darwin || linux

package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func privateDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func exchange(t *testing.T, socket string, body []byte) []byte {
	t.Helper()
	c, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(4 * time.Second))
	if _, err = c.Write(body); err != nil {
		t.Fatal(err)
	}
	c.(*net.UnixConn).CloseWrite()
	var out bytes.Buffer
	out.ReadFrom(c)
	return out.Bytes()
}

func ping(t *testing.T, loc locator) []byte {
	return append(encode(t, wireRequest{SPI: "0.2", ID: strings.Repeat("a", 32), DeploymentID: loc.DeploymentID, Contract: Contract, Op: "spi.ping", Params: json.RawMessage("{}")}), 10)
}

func launch(t *testing.T, socket, profile string) (locator, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeLocal(ctx, LocalOptions{Socket: socket, Profile: profile, Locked: profile == ""}) }()
	for range 200 {
		select {
		case err := <-done:
			cancel()
			t.Fatalf("startup failed: %v", err)
		default:
		}
		b, err := os.ReadFile(socket + ".json")
		var loc locator
		if err == nil && json.Unmarshal(b, &loc) == nil && len(loc.DeploymentID) == 64 {
			stop := func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
			return loc, stop
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	t.Fatal("host startup timed out")
	return locator{}, nil
}

func TestPrivateLockedSocket(t *testing.T) {
	socket := filepath.Join(privateDir(t), "s")
	loc, stop := launch(t, socket, "")
	defer stop()
	for _, file := range []string{socket, socket + ".json"} {
		fi, e := os.Lstat(file)
		if e != nil || fi.Mode().Perm() != 0600 {
			t.Fatalf("unsafe socket or locator %v", e)
		}
	}
	if loc.Provider != "harness-router-execution" || loc.ContractVersion != "0.1.0" {
		t.Fatal("wrong identity")
	}
	b := ping(t, loc)
	raw := exchange(t, socket, b)
	var out wireResponse
	var health readiness
	if !bytes.HasSuffix(raw, []byte{10}) || json.Unmarshal(raw, &out) != nil || !out.OK || out.ID != strings.Repeat("a", 32) || out.DeploymentID != loc.DeploymentID || json.Unmarshal(out.Result, &health) != nil || health.Ready || health.Reason != "locked" || health.DeploymentID != loc.DeploymentID {
		t.Fatal("incorrect locked response")
	}
	denied := exchange(t, socket, bytes.Replace(b, []byte("spi.ping"), []byte("effect"), 1))
	var fail wireResponse
	if json.Unmarshal(denied, &fail) != nil || fail.OK || fail.Error == nil || fail.Error.Code != "UNAVAILABLE" || fail.Error.Retryable || len(fail.Result) != 0 {
		t.Fatal("effect must fail closed")
	}
	for _, bad := range [][]byte{b[:len(b)-1], append(b, b...), bytes.Replace(b, []byte("{"), []byte("{\"spi\":\"0.2\","), 1), bytes.Replace(b, []byte("spi.ping"), []byte("spi.ping\n"), 1), bytes.Repeat([]byte("x"), 16385), bytes.Replace(b, []byte("params"), []byte("Params"), 1), bytes.Replace(b, []byte("{}"), []byte("{\"unknown\":true}"), 1)} {
		var response wireResponse
		raw := exchange(t, socket, bad)
		if len(raw) > 0 && (json.Unmarshal(raw, &response) != nil || response.OK) {
			t.Fatal("accepted malformed frame")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := ServeLocal(ctx, LocalOptions{Socket: socket, Locked: true}); err == nil {
		t.Fatal("took over a live socket")
	}
	if !bytes.Equal(exchange(t, socket, b), raw) {
		t.Fatal("lost original listener")
	}
}

func TestPrivateRestartRotatesIdentity(t *testing.T) {
	socket := filepath.Join(privateDir(t), "s")
	loc, stop := launch(t, socket, "")
	stop()
	files, err := os.ReadDir(filepath.Dir(socket))
	if err != nil || len(files) != 0 {
		t.Fatal("locked host created persistent state")
	}
	newer, stop := launch(t, socket, "")
	defer stop()
	if newer.DeploymentID == loc.DeploymentID {
		t.Fatal("deployment reused")
	}
	var out wireResponse
	if json.Unmarshal(exchange(t, socket, ping(t, loc)), &out) == nil && out.OK {
		t.Fatal("accepted stale generation")
	}
}

func TestPrivateRejectsUntrustedPath(t *testing.T) {
	dir := privateDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	socket := filepath.Join(dir, "s")
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if ServeLocal(ctx, LocalOptions{Socket: socket, Locked: true}) == nil {
		t.Fatal("accepted broad access")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []LocalOptions{{Socket: filepath.Join(dir, "link", "s"), Locked: true}, {Socket: socket}, {Socket: socket, Profile: "missing"}, {Socket: socket, Profile: "missing", Locked: true}} {
		if ServeLocal(ctx, opts) == nil {
			t.Fatal("unsafe startup")
		}
	}
}

func TestPrivateRejectsDeepNestingBeforeSchemaValidation(t *testing.T) {
	raw := strings.Repeat("{\"next\":", 24) + "{}" + strings.Repeat("}", 24) + "\n"
	if _, err := readFrame(strings.NewReader(raw)); err == nil {
		t.Fatal("accepted an unbounded frame depth")
	}
}
