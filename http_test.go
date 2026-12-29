package main

import (
	"bufio"
	"bytes"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func TestStatusRangeSet(t *testing.T) {
	good := map[string]statusRange{
		"200":     {200, 200},
		"200-299": {200, 299},
		"100-599": {100, 599},
	}
	for in, want := range good {
		var r statusRange
		if err := r.Set(in); err != nil || r != want {
			t.Errorf("Set(%q) = %v, %v; want %v", in, r, err, want)
		}
		if r.String() != in {
			t.Errorf("String() = %q, want %q", r.String(), in)
		}
	}
	for _, in := range []string{"", "ok", "99", "600", "300-200", "200-", "-200", "2xx"} {
		var r statusRange
		if err := r.Set(in); err == nil {
			t.Errorf("Set(%q) = %v, want error", in, r)
		}
	}
}

func TestParseTargetHTTP(t *testing.T) {
	for _, in := range []string{
		"http://localhost:8080/health",
		"https://example.com",
		"HTTP://example.com/",
		"http://[::1]:8080/",
		"http://[fe80::1%25eth0]:8080/",
		"http://localhost:/health",
	} {
		got, err := parseTarget(in, defaultOptions(t))
		if err != nil {
			t.Errorf("parseTarget(%q): %v", in, err)
			continue
		}
		if _, ok := got.(*httpTarget); !ok || got.String() != in {
			t.Errorf("parseTarget(%q) = %T %q", in, got, got)
		}
	}
	if _, err := parseTarget("http://", defaultOptions(t)); err == nil {
		t.Error(`parseTarget("http://"): want error`)
	}
	for _, in := range []string{
		"http://localhost:99999/health",
		"http://127.0.0.1:65536/",
		"https://[::1]:0/health",
		"http://localhost:0/",
	} {
		got, err := parseTarget(in, defaultOptions(t))
		if err == nil {
			t.Errorf("parseTarget(%q) = %v, want an invalid port error", in, got)
		}
	}
	// An empty host dials localhost, so http://:$port/ would look "up"
	// whenever something local is listening. An extra colon is a name that
	// can never resolve. Both used to be retried until --timeout.
	for _, in := range []string{
		"http://:8080/health",
		"http://user@:8080/health",
		"http://host:80:80/",
		"http://127.0.0.1:80:443/",
		"https://example.com:443:443/",
	} {
		got, err := parseTarget(in, defaultOptions(t))
		if err == nil {
			t.Errorf("parseTarget(%q) = %v, want an invalid host error", in, got)
		}
	}
}

func statusServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		if ua := r.Header.Get("User-Agent"); !strings.HasPrefix(ua, "waitfor/") {
			t.Errorf("User-Agent = %q", ua)
		}
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/down", http.StatusFound)
	})
	mux.HandleFunc("/down", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "warming up", http.StatusServiceUnavailable)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newTestHTTPTarget(t *testing.T, url string, status statusRange) *httpTarget {
	t.Helper()
	o := defaultOptions(t)
	o.status = status
	tgt, err := newHTTPTarget(url, o)
	if err != nil {
		t.Fatal(err)
	}
	return tgt.(*httpTarget)
}

func TestHTTPTargetStatus(t *testing.T) {
	srv := statusServer(t)
	tests := []struct {
		path   string
		status statusRange
		ready  bool
	}{
		{"/ok", defaultStatus, true},
		{"/moved", defaultStatus, true}, // redirects are not followed
		{"/down", defaultStatus, false},
		{"/missing", defaultStatus, false},
		{"/moved", statusRange{200, 200}, false},
		{"/down", statusRange{500, 599}, true},
		{"/missing", statusRange{404, 404}, true},
	}
	for _, tt := range tests {
		tgt := newTestHTTPTarget(t, srv.URL+tt.path, tt.status)
		err := tgt.Check(testContext(t))
		if (err == nil) != tt.ready {
			t.Errorf("%s with --status %s: err = %v, want ready=%v", tt.path, &tt.status, err, tt.ready)
		}
	}
}

func TestHTTPTargetErrorMentionsStatus(t *testing.T) {
	srv := statusServer(t)
	err := newTestHTTPTarget(t, srv.URL+"/down", defaultStatus).Check(testContext(t))
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("err = %v, want it to mention 503", err)
	}
}

func TestHTTPTargetBecomesReady(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	tgt := newTestHTTPTarget(t, srv.URL, defaultStatus)
	if pending := waitAll(testContext(t), []target{tgt}, fastPoll, nil); pending != nil {
		t.Fatalf("not ready: %v", pending[0].err)
	}
	if n := hits.Load(); n != 3 {
		t.Errorf("server saw %d requests, want 3", n)
	}
}

func TestHTTPTargetContains(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) < 3 {
			io.WriteString(w, `{"status":"starting"}`)
			return
		}
		io.WriteString(w, `{"status":"ok"}`)
	}))
	defer srv.Close()

	tgt := newTestHTTPTarget(t, srv.URL, defaultStatus)
	tgt.contains = `"status":"ok"`
	if err := tgt.Check(testContext(t)); err == nil || !strings.Contains(err.Error(), "does not contain") {
		t.Errorf("first attempt: err = %v, want a body mismatch", err)
	}
	if pending := waitAll(testContext(t), []target{tgt}, fastPoll, nil); pending != nil {
		t.Fatalf("not ready: %v", pending[0].err)
	}
	if n := hits.Load(); n != 3 {
		t.Errorf("server saw %d requests, want 3", n)
	}
}

func TestHTTPTargetContainsNeedsStatus(t *testing.T) {
	srv := statusServer(t)
	tgt := newTestHTTPTarget(t, srv.URL+"/down", defaultStatus)
	tgt.contains = "warming up"
	if err := tgt.Check(testContext(t)); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("err = %v, want the status to be checked first", err)
	}
}

func TestHTTPTargetContainsLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("x"), maxBody))
		io.WriteString(w, "ready")
	}))
	defer srv.Close()

	tgt := newTestHTTPTarget(t, srv.URL, defaultStatus)
	tgt.contains = "ready"
	err := tgt.Check(testContext(t))
	if err == nil || !strings.Contains(err.Error(), "first 1 MiB") {
		t.Errorf("err = %v, want it to say the body was only searched up to 1 MiB", err)
	}

	// The same text inside the window still matches, including when more
	// bytes follow it.
	early := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("x"), maxBody-len("ready")))
		io.WriteString(w, "ready")
		w.Write(bytes.Repeat([]byte("y"), 64))
	}))
	defer early.Close()
	tgt = newTestHTTPTarget(t, early.URL, defaultStatus)
	tgt.contains = "ready"
	if err := tgt.Check(testContext(t)); err != nil {
		t.Errorf("text inside the first 1 MiB: %v", err)
	}
}

func TestHTTPTargetContainsStreaming(t *testing.T) {
	// The server sends the text, then keeps the response open.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ready")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	tgt := newTestHTTPTarget(t, srv.URL, defaultStatus)
	tgt.contains = "ready"
	if err := attempt(testContext(t), tgt, 2*time.Second); err != nil {
		t.Errorf("text already sent: %v", err)
	}

	tgt.contains = "nope"
	err := attempt(testContext(t), tgt, 50*time.Millisecond)
	if err == nil {
		t.Fatal("matched text that was never sent")
	}
	if got := reason(err); !strings.Contains(got, "still being sent") {
		t.Errorf("reason = %q, want it to say the body was still being sent", got)
	}
}

func TestBodyContainsSplitReads(t *testing.T) {
	r := iotest.OneByteReader(strings.NewReader(`{"status":"green"}`))
	if found, err := bodyContains(r, `"status":"green"`); !found || err != nil {
		t.Errorf("bodyContains = %v, %v; want a match", found, err)
	}
}

func TestHTTPTransportDeadlineIsTheAttempt(t *testing.T) {
	// DefaultTransport dials with a 30s timeout and stops a TLS handshake
	// after 10s. Cloning it used to keep both, so --attempt-timeout could
	// not wait any longer than that.
	tgt := newTestHTTPTarget(t, "https://example.com/health", defaultStatus)
	tr, ok := tgt.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T", tgt.client.Transport)
	}
	if tr.Dial != nil || tr.DialContext != nil {
		t.Error("dial hook is set; it must not add its own timeout")
	}
	if tr.TLSHandshakeTimeout != 0 {
		t.Errorf("TLSHandshakeTimeout = %v, want 0", tr.TLSHandshakeTimeout)
	}
	if tr.ResponseHeaderTimeout != 0 {
		t.Errorf("ResponseHeaderTimeout = %v, want 0", tr.ResponseHeaderTimeout)
	}
	if !tr.DisableKeepAlives {
		t.Error("keep-alives still enabled")
	}
	if tr.Proxy == nil {
		t.Error("proxy hook was dropped")
	}

	// A peer that accepts and then says nothing must be cut off by the
	// attempt context, now that the transport has no shorter timer.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				io.Copy(io.Discard, c)
				c.Close()
			}()
		}
	}()
	tgt = newTestHTTPTarget(t, "https://"+ln.Addr().String()+"/", defaultStatus)
	start := time.Now()
	if err := attempt(testContext(t), tgt, 200*time.Millisecond); err == nil {
		t.Fatal("want a handshake error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("attempt took %v, want about 200ms", elapsed)
	}
}

func TestHTTPTargetAttemptTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()

	tgt := newTestHTTPTarget(t, srv.URL, defaultStatus)
	start := time.Now()
	if err := attempt(testContext(t), tgt, 50*time.Millisecond); err == nil {
		t.Fatal("want a timeout error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("attempt took %v, want about 50ms", elapsed)
	}
}

func TestHTTPSTarget(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // quiet the expected handshake failure
	srv.StartTLS()
	defer srv.Close()

	tgt := newTestHTTPTarget(t, srv.URL, defaultStatus)
	if err := tgt.Check(testContext(t)); err == nil {
		t.Error("untrusted certificate: want error")
	}
	tgt.client.Transport = srv.Client().Transport
	if err := tgt.Check(testContext(t)); err != nil {
		t.Errorf("trusted certificate: %v", err)
	}
}

func TestRunHTTP(t *testing.T) {
	srv := statusServer(t)
	var stdout, stderr bytes.Buffer
	if code := run([]string{srv.URL + "/ok", "-t", "5s"}, &stdout, &stderr); code != exitReady {
		t.Errorf("/ok: exit %d; stderr: %s", code, stderr.String())
	}
	stderr.Reset()
	if code := run([]string{srv.URL + "/down", "--status", "200-299", "-t", "200ms", "-i", "20ms"}, &stdout, &stderr); code != exitTimeout {
		t.Errorf("/down: exit %d, want %d; stderr: %s", code, exitTimeout, stderr.String())
	}
	stderr.Reset()
	if code := run([]string{srv.URL + "/ok", "--contains", "ok", "-t", "5s"}, &stdout, &stderr); code != exitReady {
		t.Errorf("/ok --contains ok: exit %d; stderr: %s", code, stderr.String())
	}
	stderr.Reset()
	if code := run([]string{srv.URL + "/ok", "--contains", "nope", "-t", "200ms", "-i", "20ms"}, &stdout, &stderr); code != exitTimeout {
		t.Errorf("/ok --contains nope: exit %d, want %d", code, exitTimeout)
	}
	stderr.Reset()
	// An empty value used to skip the body check, so this returned 0.
	if code := run([]string{srv.URL + "/ok", "--contains", "", "-t", "1s"}, &stdout, &stderr); code != exitUsage {
		t.Errorf("/ok --contains empty: exit %d, want %d; stderr: %s", code, exitUsage, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--contains must not be empty") {
		t.Errorf("/ok --contains empty: stderr = %q", stderr.String())
	}
	stderr.Reset()
	if code := run([]string{srv.URL + "/ok", "--status", "2xx"}, &stdout, &stderr); code != exitUsage {
		t.Errorf("--status 2xx: exit %d, want %d", code, exitUsage)
	}
	stderr.Reset()
	if code := run([]string{"http://localhost:99999/health"}, &stdout, &stderr); code != exitUsage {
		t.Errorf("port 99999: exit %d, want %d; stderr: %s", code, exitUsage, stderr.String())
	}
}

func TestHTTPTargetRedactsPassword(t *testing.T) {
	const secret = "s3cret-token"
	var gotUser, gotPass string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser, gotPass, _ = r.BasicAuth()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	raw := strings.Replace(srv.URL, "://", "://user:"+secret+"@", 1) + "/health"
	var stdout, stderr bytes.Buffer
	if code := run([]string{raw, "-t", "2s"}, &stdout, &stderr); code != exitReady {
		t.Fatalf("exit %d; stderr: %s", code, stderr.String())
	}
	if gotUser != "user" || gotPass != secret {
		t.Fatalf("server saw user %q pass %q; the request must still authenticate", gotUser, gotPass)
	}
	out := stderr.String()
	if strings.Contains(out, secret) {
		t.Errorf("progress printed the password:\n%s", out)
	}
	if !strings.Contains(out, "user:xxxxx@") {
		t.Errorf("progress = %q, want the password redacted", out)
	}
}

func TestUsageErrorsRedactPassword(t *testing.T) {
	const secret = "s3cret-token"
	cases := []string{
		"http://user:" + secret + "@host:99999/health",
		"http://user:" + secret + "@host:80:80/",
		"http://user:" + secret + "@",
		"ftp://user:" + secret + "@host/file",
		"tcp://user:" + secret + "@db:5432",
		"user:" + secret + "@db:5432",
		"user:" + secret + "@db",
		// url.Parse rejects these, and the raw text used to be quoted with
		// the password still in it.
		"http://user:" + secret + "@host/%zz",
		"http://user:" + secret + "@host/%",
		"http://user:" + secret + "%zz@host/health",
		"http://user:my " + secret + "@host/health",
		"ftp://user:" + secret + "@host/%zz",
		"user:" + secret + "%zz@db:5432",
		"tcp://user:" + secret + "%2g@db:5432",
		"http://user:" + secret + "@host:80:80/%zz",
		"http://user:" + secret + "@[::1]/health\n",
	}
	for _, raw := range cases {
		var stdout, stderr bytes.Buffer
		start := time.Now()
		code := run([]string{raw, "-t", "5s"}, &stdout, &stderr)
		if code != exitUsage {
			t.Errorf("%s: exit %d, want %d; stderr: %s", raw, code, exitUsage, stderr.String())
			continue
		}
		if time.Since(start) > time.Second {
			t.Errorf("%s: took %v; a bad URL was retried", raw, time.Since(start))
		}
		out := stderr.String()
		if strings.Contains(out, secret) {
			t.Errorf("usage error printed the password:\n%s", out)
		}
		if !strings.Contains(out, "xxxxx") {
			t.Errorf("usage error = %q, want the password redacted", out)
		}
	}

	// The flag package quotes a bad flag value itself, so a URL passed as
	// a duration never reaches the target parser.
	var stdout, stderr bytes.Buffer
	raw := "http://user:" + secret + "@host/%zz"
	if code := run([]string{"-t", raw}, &stdout, &stderr); code != exitUsage {
		t.Fatalf("-t %s: exit %d, want %d; stderr: %s", raw, code, exitUsage, stderr.String())
	}
	if strings.Contains(stderr.String(), secret) || !strings.Contains(stderr.String(), "xxxxx") {
		t.Errorf("flag error = %q, want the password redacted", stderr.String())
	}
}

func TestHTTPStatusDropsControlCharacters(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		for {
			line, err := br.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
		}
		// A carriage return redraws the timeout line from column zero, and
		// an escape can clear the screen. Both arrive in the reason phrase.
		io.WriteString(c, "HTTP/1.1 503 bad\r\x1b[2Jready after 0s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	}()

	tgt := newTestHTTPTarget(t, "http://"+ln.Addr().String()+"/", defaultStatus)
	err = tgt.Check(testContext(t))
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(err.Error(), "\r") || strings.Contains(err.Error(), "\x1b") {
		t.Errorf("err = %q, want control characters removed", err)
	}
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("err = %q, want the status code", err)
	}
	if strings.ContainsAny(reason(err), "\r\n\x1b") {
		t.Errorf("reason = %q, want a single plain line", reason(err))
	}
}

func TestRunRejectsUndialableHTTPHost(t *testing.T) {
	srv := statusServer(t)
	_, port, ok := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	if !ok || port == "" {
		t.Fatalf("server URL %q", srv.URL)
	}
	// Something is listening on this port. The empty host must still be a
	// usage error, not a successful dial of localhost.
	urls := []string{
		"http://:" + port + "/ok",
		"http://host:80:80/health",
		"http://127.0.0.1:80:443/",
	}
	for _, raw := range urls {
		var stdout, stderr bytes.Buffer
		start := time.Now()
		code := run([]string{raw, "-t", "5s"}, &stdout, &stderr)
		if code != exitUsage {
			t.Errorf("%s: exit %d, want %d; stderr: %s", raw, code, exitUsage, stderr.String())
		}
		if time.Since(start) > time.Second {
			t.Errorf("%s: took %v; an undialable URL was retried", raw, time.Since(start))
		}
	}
}
