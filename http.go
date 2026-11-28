package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// maxBody caps how much of a response body --contains searches.
const maxBody = 1 << 20

// errBodyLimit means text was not found and the body was at least maxBody
// bytes, so the rest was not searched.
var errBodyLimit = errors.New("body limit")

// httpTarget is ready once a GET request returns an accepted status and, if
// contains is set, a body containing that text. Redirects are not followed:
// a 3xx is itself a sign of life, and the default range accepts it.
type httpTarget struct {
	url      string // requested as given, so a password is still sent
	display  string // progress text, with any password redacted
	status   statusRange
	contains string
	client   *http.Client
}

func newHTTPTarget(raw string, o *options) (target, error) {
	u, err := url.Parse(raw)
	// Usage errors quote the URL, and they land in the same logs as
	// progress. Hide a password before any of those messages are built.
	shown := redactUserPassword(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid URL %q", shown)
	}
	// url.Parse accepts targets that can never be dialed, or that dial a
	// different host than the one written. A TCP target rejects a bad port
	// up front; an HTTP target used to retry these until --timeout.
	// http://:8080/ has an empty host, and the client dials that as
	// localhost. http://host:80:80/ is parsed with host "host:80".
	if port := u.Port(); port != "" {
		n, nerr := strconv.Atoi(port)
		if nerr != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("invalid port %q in %q", port, shown)
		}
	}
	if host := u.Hostname(); !validHTTPHost(host) {
		return nil, fmt.Errorf("invalid host %q in %q", host, shown)
	}
	// Progress is written to stderr, which CI logs keep. Redact a URL
	// password the way net/url does; the request still uses raw.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableKeepAlives = true // every attempt should open a fresh connection
	// The clone copies DefaultTransport's 30s dial timeout and 10s TLS
	// handshake timeout. Either one ends the attempt before a longer
	// --attempt-timeout. The request context is the only deadline.
	tr.Dial = nil
	tr.DialContext = nil
	tr.TLSHandshakeTimeout = 0
	tr.ResponseHeaderTimeout = 0
	return &httpTarget{
		url:      raw,
		display:  shown,
		status:   o.status,
		contains: o.contains,
		client: &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// validHTTPHost reports whether host is a name the HTTP client can dial.
// Hostname() strips brackets, so a colon means IPv6 (optionally with a
// zone) rather than a hostname. Anything else with a colon is an authority
// url.Parse split in the wrong place.
func validHTTPHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.IndexByte(host, ':') < 0 {
		return true
	}
	ip, zone, hasZone := strings.Cut(host, "%")
	if hasZone && (zone == "" || strings.ContainsRune(zone, '%')) {
		return false
	}
	return net.ParseIP(ip) != nil
}

// redactUserPassword returns raw with a URL userinfo password replaced by
// "xxxxx". A target written without a scheme, such as "user:pass@host:port",
// is parsed as a tcp URL so the password is still hidden. Anything that is
// not a URL with a password is returned unchanged.
func redactUserPassword(raw string) string {
	if redacted, ok := redactedURL(raw); ok {
		return redacted
	}
	if !strings.Contains(raw, "://") && strings.Contains(raw, "@") {
		if redacted, ok := redactedURL("tcp://" + raw); ok {
			return strings.TrimPrefix(redacted, "tcp://")
		}
	}
	return raw
}

func redactedURL(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return "", false
	}
	if _, ok := u.User.Password(); !ok {
		return "", false
	}
	return u.Redacted(), true
}

func (t *httpTarget) String() string {
	if t.display != "" {
		return t.display
	}
	return t.url
}

func (t *httpTarget) Check(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "waitfor/"+versionString())
	resp, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if !t.status.contains(resp.StatusCode) {
		return fmt.Errorf("got %s", resp.Status)
	}
	if t.contains != "" {
		found, err := bodyContains(resp.Body, t.contains)
		switch {
		case found:
			return nil
		case errors.Is(err, context.DeadlineExceeded):
			// There was a response, so don't let this be reported as
			// "no response": its body was still coming when time ran out.
			return fmt.Errorf("body does not contain %q; it was still being sent", t.contains)
		case errors.Is(err, errBodyLimit):
			return fmt.Errorf("body does not contain %q in the first 1 MiB", t.contains)
		case err != nil:
			return fmt.Errorf("reading body: %w", err)
		}
		return fmt.Errorf("body does not contain %q", t.contains)
	}
	return nil
}

// bodyContains reports whether the first maxBody bytes of r contain text. It
// returns as soon as text has been read, so a body that is still being
// streamed can match.
func bodyContains(r io.Reader, text string) (bool, error) {
	r = io.LimitReader(r, maxBody)
	var body []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			// Search only the new bytes, plus enough of the old ones to
			// catch a match split across two reads.
			from := max(0, len(body)-len(text)+1)
			body = append(body, buf[:n]...)
			if bytes.Contains(body[from:], []byte(text)) {
				return true, nil
			}
		}
		if err == io.EOF {
			if len(body) >= maxBody {
				return false, errBodyLimit
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// statusRange is an inclusive range of HTTP status codes, written as "200"
// or "200-299" on the command line.
type statusRange struct {
	lo, hi int
}

var defaultStatus = statusRange{200, 399}

func (r *statusRange) String() string {
	if r.lo == r.hi {
		return strconv.Itoa(r.lo)
	}
	return fmt.Sprintf("%d-%d", r.lo, r.hi)
}

func (r *statusRange) Set(s string) error {
	errBad := errors.New("want a status code like 200 or a range like 200-299")
	loStr, hiStr, isRange := strings.Cut(s, "-")
	lo, err := strconv.Atoi(loStr)
	if err != nil {
		return errBad
	}
	hi := lo
	if isRange {
		if hi, err = strconv.Atoi(hiStr); err != nil {
			return errBad
		}
	}
	if lo < 100 || hi > 599 || lo > hi {
		return errBad
	}
	r.lo, r.hi = lo, hi
	return nil
}

func (r statusRange) contains(code int) bool {
	return code >= r.lo && code <= r.hi
}
