package pairing

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewCodeIsCanonical(t *testing.T) {
	c, err := NewCode()
	if err != nil {
		t.Fatal(err)
	}
	s := string(c)
	// 12 chars + 2 hyphens = 14
	if len(s) != CodeLength+2 {
		t.Fatalf("expected %d chars including hyphens, got %d (%q)", CodeLength+2, len(s), s)
	}
	if s[4] != '-' || s[9] != '-' {
		t.Errorf("expected hyphens at index 4 and 9, got %q", s)
	}
}

func TestCodeNormalize(t *testing.T) {
	cases := map[string]string{
		"abcd-efgh-ijkl":   "ABCD-EFGH-IJKL",
		"ABCDEFGHIJKL":     "ABCD-EFGH-IJKL",
		"abcdefghijkl":     "ABCD-EFGH-IJKL",
		"ab cd-ef gh-ijkl": "ABCD-EFGH-IJKL",
	}
	for in, want := range cases {
		got := Code(in).Normalize().String()
		if got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCodeEqualConstantTime(t *testing.T) {
	a := Code("ABCD-EFGH-IJKL")
	if !a.Equal(Code("abcd-efgh-ijkl")) {
		t.Error("case-insensitive equal failed")
	}
	if a.Equal(Code("ZZZZ-ZZZZ-ZZZZ")) {
		t.Error("different codes reported equal")
	}
}

func TestDeriveKeySymmetric(t *testing.T) {
	secret := bytes.Repeat([]byte{0xAB}, 32)
	code := Code("ABCD-EFGH-IJKL")
	k1, fp1, err := DeriveKey(secret, code)
	if err != nil {
		t.Fatal(err)
	}
	k2, fp2, err := DeriveKey(secret, code)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(k1, k2) {
		t.Error("identical inputs produced different keys")
	}
	if fp1 != fp2 {
		t.Errorf("fingerprints differ: %s vs %s", fp1, fp2)
	}
	if len(k1) != 32 {
		t.Errorf("expected 32-byte key, got %d", len(k1))
	}
}

func TestDeriveKeyDiffersOnDifferentCode(t *testing.T) {
	secret := bytes.Repeat([]byte{0xAB}, 32)
	k1, _, _ := DeriveKey(secret, Code("ABCD-EFGH-IJKL"))
	k2, _, _ := DeriveKey(secret, Code("ZZZZ-ZZZZ-ZZZZ"))
	if bytes.Equal(k1, k2) {
		t.Error("different codes must produce different derived keys (MITM defense)")
	}
}

func TestDeriveKeyDiffersOnDifferentSecret(t *testing.T) {
	code := Code("ABCD-EFGH-IJKL")
	k1, _, _ := DeriveKey(bytes.Repeat([]byte{0x01}, 32), code)
	k2, _, _ := DeriveKey(bytes.Repeat([]byte{0x02}, 32), code)
	if bytes.Equal(k1, k2) {
		t.Error("different shared secrets must produce different keys")
	}
}

// TestRunSourceTimesOut proves the source-side listener does not hang forever
// when no sink connects.
func TestRunSourceTimesOut(t *testing.T) {
	// Override the timeout via a context.
	addr := freeAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, _, err := RunSource(ctx, addr, "laptop.test", io.Discard)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
}

// TestRunSourceRejectsBadCode exercises the source's auth path: spin up the
// listener, post a request with the wrong code, expect 401 and no derived key.
func TestRunSourceRejectsBadCode(t *testing.T) {
	addr := freeAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	wg.Go(func() {
		// Source-side error not checked: we cancel the ctx below, which
		// returns context.Canceled. The signal we care about is that the
		// sink call returns the right rejection.
		_, _, _ = RunSource(ctx, addr, "laptop.test", io.Discard)
	})

	waitForListen(t, addr)

	// Post with a known-wrong code.
	curve := ecdh.X25519()
	priv, _ := curve.GenerateKey(rand.Reader)
	_, err := RunSink(ctx, "http://"+addr+"/pair", Code("WRON-GCOD-EXXX"), "macmini.test")
	if err == nil {
		t.Error("sink should fail with wrong code")
	}
	if !strings.Contains(err.Error(), "invalid pairing code") {
		t.Errorf("expected 'invalid pairing code', got: %v", err)
	}
	_ = priv
	cancel()
	wg.Wait()
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func waitForListen(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err == nil {
			conn.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("listener never came up on %s", addr)
}

// syncBuf is a goroutine-safe writer for capturing the source banner.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func bannerCode(t *testing.T, buf *syncBuf) Code {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(buf.String(), "\n") {
			if _, after, ok := strings.Cut(line, "pairing code:"); ok {
				return Code(strings.TrimSpace(after))
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("banner never printed a code")
	return ""
}

// TestRunSourceNodeBound covers AE2: a caller the node check refuses gets
// 403 and does not consume the code; the allowed caller then pairs with the
// same code. The node check runs before the code check.
func TestRunSourceNodeBound(t *testing.T) {
	addr := freeAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var allowed atomic.Bool
	buf := &syncBuf{}
	type out struct {
		res *HandshakeResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, _, err := RunSourceWithOptions(ctx, addr, "laptop.test", buf, SourceOptions{
			SinkCommand: func(c Code) string {
				return "agentcookie wizard install --as sink --from laptop.ts.net --code " + string(c)
			},
			AuthorizeNode: func(*http.Request) error {
				if allowed.Load() {
					return nil
				}
				return errors.New("node not allowed")
			},
		})
		done <- out{res, err}
	}()
	waitForListen(t, addr)
	code := bannerCode(t, buf)

	if !strings.Contains(buf.String(), "--from laptop.ts.net --code "+string(code)) {
		t.Errorf("banner should print the sink command, got:\n%s", buf.String())
	}

	// Wrong node, right code: 403, even with a wrong code the node check wins.
	_, err := RunSink(ctx, "http://"+addr+"/pair", code, "mini.test")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("wrong node should get 403, got %v", err)
	}
	_, err = RunSink(ctx, "http://"+addr+"/pair", Code("WRON-GCOD-EXXX"), "mini.test")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("wrong node + wrong code should still get 403, got %v", err)
	}

	// Right node, wrong code: 401.
	allowed.Store(true)
	_, err = RunSink(ctx, "http://"+addr+"/pair", Code("WRON-GCOD-EXXX"), "mini.test")
	if err == nil || !strings.Contains(err.Error(), "invalid pairing code") {
		t.Fatalf("right node + wrong code should be 401, got %v", err)
	}

	// Right node, right code: pairs, so the code survived the earlier 403s.
	res, err := RunSink(ctx, "http://"+addr+"/pair", code, "mini.test")
	if err != nil {
		t.Fatalf("right node + right code should pair: %v", err)
	}
	if o := <-done; o.err != nil || !bytes.Equal(o.res.Key, res.Key) {
		t.Fatalf("source side: %+v", o)
	}
}

// TestRunSourceDefaultBannerUnchanged keeps the low-level `pair --as source`
// banner and behavior as they were.
func TestRunSourceDefaultBannerUnchanged(t *testing.T) {
	addr := freeAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	buf := &syncBuf{}
	go func() { _, _, _ = RunSource(ctx, addr, "laptop.test", buf) }()
	waitForListen(t, addr)
	code := bannerCode(t, buf)
	want := "agentcookie pair --as sink --peer laptop.test --pair-url http://" + addr + "/pair --code " + string(code)
	if !strings.Contains(buf.String(), want) {
		t.Errorf("default banner changed; want %q in:\n%s", want, buf.String())
	}
}
