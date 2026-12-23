// Copyright 2024-2026 George (earentir) Pantazis (https://earentir.dev)
// SPDX-License-Identifier: GPL-2.0-only

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dnsplane/config"
	"dnsplane/daemon"
	"dnsplane/data"
)

func startTestSessions(t *testing.T) string {
	t.Helper()
	loaded, err := config.LoadFromPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data.SetConfig(loaded)
	data.InitializeJSONFiles()
	data.GetInstance()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go acceptInteractiveSessions(ln, nil)
	return ln.Addr().String()
}

func TestServerStatusWhileClientConnected(t *testing.T) {
	addr := startTestSessions(t)
	lock := appState.TUISessionMutex()
	lock.Lock() // a connected client holds this
	defer lock.Unlock()

	track := appState.TrackListener(daemon.ListenerDoT, ":853")
	track.Done(errNoTLSFiles)
	st, err := fetchServerStatus(addr)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Running || st.Limited || st.Version != appVersion {
		t.Errorf("unexpected status: %+v", st)
	}
	if len(st.Problems) != 1 || !strings.HasPrefix(st.Problems[0], "DoT failed") {
		t.Errorf("problems = %v, want the failed DoT listener", st.Problems)
	}
}

func TestFetchServerStatusOtherServers(t *testing.T) {
	for _, tc := range []struct {
		name, reply, version string
		ok                   bool
	}{
		{"older dnsplane", "dnsplane-tui 1.4.201\n", "1.4.201", true},
		{"older dnsplane, busy", "dnsplane-tui-busy 10.0.0.1:5 2026-01-01T00:00:00Z\n", "", true},
		{"something else", "HTTP/1.1 400 Bad Request\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				buf := make([]byte, 64)
				_, _ = conn.Read(buf)
				_, _ = conn.Write([]byte(tc.reply))
				_ = conn.Close()
			}()
			st, err := fetchServerStatus(ln.Addr().String())
			if !tc.ok {
				if !errors.Is(err, errNotDnsplane) {
					t.Errorf("err = %v, want errNotDnsplane", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !st.Limited || st.Version != tc.version {
				t.Errorf("got %+v", st)
			}
		})
	}
}

func TestFindServerNotRunning(t *testing.T) {
	_, err := findServer([]string{filepath.Join(t.TempDir(), "none.socket")})
	if !errors.Is(err, errServerNotRunning) {
		t.Errorf("err = %v, want errServerNotRunning", err)
	}
}

func resultFor(c *checker, item string) string {
	for _, r := range c.results {
		if r.Item == item {
			return r.Status
		}
	}
	return ""
}

func TestCheckPorts(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	taken := ln.Addr().String()

	cfg := &config.Config{DNSBind: "127.0.0.1", DNSPort: "none", ClientTCPAddress: taken, PprofEnabled: true, PprofListen: taken}
	c := &checker{cfg: cfg}
	c.checkPorts()
	for item, want := range map[string]string{
		daemon.ListenerDNSUDP:    checkFail, // not a port
		daemon.ListenerClientTCP: checkFail, // used by another program
		daemon.ListenerPprof:     checkFail, // same port as Client TCP
	} {
		if got := resultFor(c, item); got != want {
			t.Errorf("%s = %q, want %s", item, got, want)
		}
	}

	c = &checker{cfg: cfg, running: &serverStatus{Listeners: []daemon.ListenerState{{Name: daemon.ListenerClientTCP, Address: taken, State: daemon.ListenerUp}}}}
	c.checkPorts()
	if got := resultFor(c, daemon.ListenerClientTCP); got != checkOK {
		t.Errorf("port of the running dnsplane = %q, want OK", got)
	}
}

func TestCheckCertPair(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		start, end time.Duration
		want       string
	}{
		{"valid", -time.Hour, 90 * 24 * time.Hour, checkOK},
		{"expires soon", -time.Hour, 24 * time.Hour, checkWarn},
		{"expired", -2 * time.Hour, -time.Hour, checkFail},
		{"not yet valid", time.Hour, 90 * 24 * time.Hour, checkFail},
	} {
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(tc.start), NotAfter: now.Add(tc.end)}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		certFile := filepath.Join(dir, "cert.pem")
		if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, msg := checkCertPair(certFile, keyFile, now); got != tc.want {
			t.Errorf("%s: got %s (%s), want %s", tc.name, got, msg, tc.want)
		}
	}
}

func TestRedactURL(t *testing.T) {
	got := redactURL("https://user:secret@example.com/r.json?token=secret")
	if strings.Contains(got, "secret") {
		t.Errorf("secret left in %s", got)
	}
}

func TestCheckPrintColour(t *testing.T) {
	c := &checker{}
	c.add("Ports", checkOK, "a", "fine")
	c.add("Ports", checkFail, "b", "broken")
	var plain, coloured strings.Builder
	c.print(&plain, false)
	c.print(&coloured, true)
	if strings.Contains(plain.String(), "\x1b") {
		t.Error("plain output has colour codes")
	}
	stripped := strings.NewReplacer("\x1b[32m", "", "\x1b[31m", "", "\x1b[0m", "").Replace(coloured.String())
	if stripped != plain.String() {
		t.Errorf("coloured layout differs from plain:\n%s\n%s", stripped, plain.String())
	}
	if !strings.Contains(coloured.String(), "\x1b[31mFAIL\x1b[0m") {
		t.Error("FAIL is not red")
	}
}
