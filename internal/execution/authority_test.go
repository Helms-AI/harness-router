//go:build darwin || linux

package execution

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type verifierFixture struct {
	profile                                            string
	config                                             localProfile
	offline, unmetered, stale, substitute, wrongSigner atomic.Bool
	calls                                              atomic.Int32
}

func verifier(t *testing.T) *verifierFixture {
	t.Helper()
	dir := privateDir(t)
	key, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a := &verifierFixture{profile: filepath.Join(dir, "profile")}
	a.config = localProfile{Directory: filepath.Join(dir, "store"), Socket: filepath.Join(dir, "auth"), PID: os.Getpid(), Key: key,
		Enrollment: enrollment{ID: "enrollment", IssuerID: "authority", InstallationID: "install-1", ProjectID: "project-1", MissionID: "mission-1", Revision: "revision-1", BudgetID: "shared-limit", Currency: "USD", CeilingMicros: 1000}}
	if err := os.WriteFile(a.profile, encode(t, a.config), 0600); err != nil {
		t.Fatal(err)
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: a.config.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if os.Chmod(a.config.Socket, 0600) != nil {
		t.Fatal("permission")
	}
	done := make(chan struct{})
	t.Cleanup(func() { l.Close(); <-done })
	go func() {
		defer close(done)
		for {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			a.respond(c, signer)
			c.Close()
		}
	}()
	return a
}

func (a *verifierFixture) respond(c *net.UnixConn, signer ed25519.PrivateKey) {
	c.SetDeadline(time.Now().Add(3 * time.Second))
	b, err := readFrame(c)
	var r authorityRequest
	if err != nil || json.Unmarshal(b, &r) != nil || a.offline.Load() {
		return
	}
	var value []byte
	g := sample().grants["run-1"]
	g.Scope.ProviderID = localID
	switch r.Operation {
	case "enroll", "status":
		value, _ = json.Marshal(attestation{Active: true, Metered: !a.unmetered.Load(), Fenced: true, Fresh: r.Operation == "enroll"})
	case "authorize":
		g.Metered = !a.unmetered.Load()
		value, _ = json.Marshal(g)
	case "apply":
		a.calls.Add(1)
		value, _ = json.Marshal(applied{true})
	case "verify":
		proof := sample().proof
		proof.Owner = g.Initial
		value, _ = json.Marshal(proof)
	default:
		return
	}
	expires := time.Now().Add(time.Second)
	if a.stale.Load() {
		expires = expires.Add(-time.Hour)
	}
	body, _ := json.Marshal(signedBody{expires.UnixMilli(), value})
	if a.substitute.Load() {
		b = append(b, 32)
	}
	sig := ed25519.Sign(signer, append(append([]byte("execution-authority@1\n"), b...), append([]byte{10}, body...)...))
	if a.wrongSigner.Load() {
		sig[0] ^= 1
	}
	out, _ := json.Marshal(signedReply{body, sig})
	_ = writeFrame(c, out)
}

func TestAuthorityChannelEnrollment(t *testing.T) {
	a := verifier(t)
	for _, bad := range []*atomic.Bool{&a.wrongSigner, &a.unmetered, &a.stale, &a.substitute, &a.offline} {
		bad.Store(true)
		if ProvisionLocal(context.Background(), a.profile) == nil {
			t.Fatal("enrolled without authority")
		}
		bad.Store(false)
		if _, err := os.Stat(a.config.Directory); !os.IsNotExist(err) {
			t.Fatal("created store on denial")
		}
	}
	if err := ProvisionLocal(context.Background(), a.profile); err != nil {
		t.Fatal(err)
	}
	if ProvisionLocal(context.Background(), a.profile) == nil {
		t.Fatal("provisioned twice")
	}
	altered := a.config
	altered.Enrollment.CeilingMicros++
	if err := os.WriteFile(a.profile, encode(t, altered), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openActive(a.profile, strings.Repeat("b", 64)); err == nil {
		t.Fatal("accepted changed enrollment")
	}
}

func TestAuthorityChannelEndToEnd(t *testing.T) {
	a := verifier(t)
	if err := ProvisionLocal(context.Background(), a.profile); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(filepath.Dir(a.profile), "s")
	loc, stop := launch(t, socket, a.profile)
	defer func() { stop() }()
	send := func(op string, b json.RawMessage) wireResponse {
		t.Helper()
		id, err := nonce()
		if err != nil {
			t.Fatal(err)
		}
		req := wireRequest{"0.2", id, loc.DeploymentID, Contract, op, b}
		var out wireResponse
		raw := exchange(t, socket, append(encode(t, req), 10))
		if json.Unmarshal(raw, &out) != nil || out.ID != id || out.locator != loc {
			t.Fatalf("invalid %s response", op)
		}
		return out
	}
	status := func(want bool) {
		var h readiness
		if json.Unmarshal(send("spi.ping", json.RawMessage("{}")).Result, &h) != nil || h.Ready != want {
			t.Fatalf("readiness %v", want)
		}
	}
	status(true)
	g := sample().grants["run-1"]
	g.Scope.ProviderID = localID
	reserve := encode(t, reserveInput{write{g.Scope, "reserve"}, g.Initial, 700})
	a.unmetered.Store(true)
	status(false)
	if send("reserve", reserve).OK {
		t.Fatal("unmetered")
	}
	a.unmetered.Store(false)
	if !send("reserve", reserve).OK {
		t.Fatal("reserve")
	}
	action := encode(t, effectInput{holding(g, "apply"), g.Initial, g.ActionRef, g.EffectID})
	if !send("effect", action).OK {
		t.Fatal("effect")
	}
	if !send("commit", encode(t, commitInput{holding(g, "commit"), g.Initial, "terminal-1"})).OK {
		t.Fatal("commit")
	}
	stop()
	loc, stop = launch(t, socket, a.profile)
	receipt := encode(t, receiptInput{g.Scope, g.Initial})
	if !send("receipt", receipt).OK || send("effect", action).OK || a.calls.Load() != 1 {
		t.Fatal("restart lost commitment")
	}
	a.wrongSigner.Store(true)
	status(false)
	if send("receipt", receipt).OK {
		t.Fatal("unverified disclosure")
	}
}

func TestAuthorityChannelCannotUseReplacedStore(t *testing.T) {
	a := verifier(t)
	if err := ProvisionLocal(context.Background(), a.profile); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(filepath.Dir(a.profile), "s")
	loc, stop := launch(t, socket, a.profile)
	defer stop()
	path := filepath.Join(a.config.Directory, "execution.sqlite")
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	var out wireResponse
	var h readiness
	if json.Unmarshal(exchange(t, socket, ping(t, loc)), &out) != nil || json.Unmarshal(out.Result, &h) != nil || h.Ready {
		t.Fatal("replacement still ready")
	}
}
