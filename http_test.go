package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type testClock struct {
	now   time.Time
	waits []time.Duration
}

func newTestClock() *testClock { return &testClock{now: time.Unix(1_800_000_000, 0 /* nsec */)} }

func (c *testClock) Now() time.Time { return c.now }

func (c *testClock) Wait(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.waits = append(c.waits, delay)
	c.now = c.now.Add(delay)
	return nil
}

func TestRetriesPreservePartialOutputWithoutDuplicates(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch requests.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, "temporarily unavailable")
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "10000")
			fmt.Fprint(w, `[["original","timestamp","statuscode","mimetype"],["https://example.com/a","20240101010203","200","text/html"],`)
		default:
			fmt.Fprint(w, testPage([][]string{testRow("https://example.com/a"), testRow("https://example.com/b")}, "" /* resume */))
		}
	}))
	defer server.Close()
	clock := newTestClock()
	cfg := runConfig{endpoint: server.URL, client: server.Client(), now: clock.Now, wait: clock.Wait}
	var out, logs bytes.Buffer
	code := run(t.Context(), []string{"-verbose", "example.com"}, unreadableInput{}, &out, &logs, cfg)
	if code != 0 || requests.Load() != 3 || out.String() != "https://example.com/a\nhttps://example.com/b\n" {
		t.Fatalf("exit=%d requests=%d out=%q logs=%s", code, requests.Load(), out.String(), logs.String())
	}
	if !slices.Equal(clock.waits, []time.Duration{5 * time.Second, 6 * time.Second}) || !strings.Contains(logs.String(), "retries=2") {
		t.Fatalf("waits=%v logs=%s", clock.waits, logs.String())
	}
	if !strings.Contains(logs.String(), "level=DEBUG") || !strings.Contains(logs.String(), "page=1") || !strings.Contains(logs.String(), "status=200") {
		t.Fatalf("missing verbose request details: %s", logs.String())
	}
}

func TestRetryBudgetAndLongRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name       string
		header     string
		args       []string
		requests   int32
		waits      []time.Duration
		logMessage string
	}{
		{name: "budget", args: []string{"-retries", "1", "example.com"}, requests: 2, waits: []time.Duration{3 * time.Second}},
		{name: "no retries", args: []string{"-retries", "0", "example.com"}, requests: 1},
		{name: "long server wait", header: "120", args: []string{"example.com"}, requests: 1, logMessage: "retry_after=120"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Retry-After", tc.header)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer server.Close()
			clock := newTestClock()
			cfg := runConfig{endpoint: server.URL, client: server.Client(), now: clock.Now, wait: clock.Wait}
			var out, logs bytes.Buffer
			code := run(t.Context(), tc.args, unreadableInput{}, &out, &logs, cfg)
			if code != 1 || requests.Load() != tc.requests || !slices.Equal(clock.waits, tc.waits) || !strings.Contains(logs.String(), tc.logMessage) {
				t.Fatalf("exit=%d requests=%d waits=%v logs=%s", code, requests.Load(), clock.waits, logs.String())
			}
		})
	}
}

func TestPacingIncludesTargetsAndPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("resumeKey") == "" {
			fmt.Fprint(w, testPage([][]string{testRow("https://" + r.URL.Query().Get("url") + "/a")}, "next"))
		} else {
			fmt.Fprint(w, "[]")
		}
	}))
	defer server.Close()
	clock := newTestClock()
	cfg := runConfig{endpoint: server.URL, client: server.Client(), now: clock.Now, wait: clock.Wait}
	var out, logs bytes.Buffer
	code := run(t.Context(), []string{"example.com", "example.org"}, unreadableInput{}, &out, &logs, cfg)
	if code != 0 || !slices.Equal(clock.waits, []time.Duration{3 * time.Second, 3 * time.Second, 3 * time.Second}) {
		t.Fatalf("exit=%d waits=%v logs=%s", code, clock.waits, logs.String())
	}
}

func TestRetryAfterFormats(t *testing.T) {
	now := time.Unix(1_800_000_000, 0 /* nsec */).UTC()
	for _, tc := range []struct {
		value string
		want  time.Duration
		valid bool
	}{
		{value: "", valid: false},
		{value: "12", want: 12 * time.Second, valid: true},
		{value: "0", valid: true},
		{value: now.Add(8 * time.Second).Format(http.TimeFormat), want: 8 * time.Second, valid: true},
		{value: now.Add(-time.Hour).Format(http.TimeFormat), valid: true},
		{value: "-1", valid: false},
		{value: "later", valid: false},
	} {
		got, valid := parseRetryAfter(tc.value, now)
		if got != tc.want || valid != tc.valid {
			t.Errorf("%q = %v,%v, want %v,%v", tc.value, got, valid, tc.want, tc.valid)
		}
	}
}

func TestCancellationDuringPacing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, testPage([][]string{testRow("https://example.com/a")}, "next"))
	}))
	defer server.Close()
	cfg := testConfig(server)
	cfg.wait = func(_ context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	}
	var out, logs bytes.Buffer
	if code := run(ctx, []string{"example.com"}, unreadableInput{}, &out, &logs, cfg); code != 130 || requests.Load() != 1 {
		t.Fatalf("exit=%d requests=%d logs=%s", code, requests.Load(), logs.String())
	}
}

func TestRedirectsDoNotBypassPacing(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "/other", http.StatusMovedPermanently)
	}))
	defer server.Close()
	var out, logs bytes.Buffer
	code := run(t.Context(), []string{"example.com"}, unreadableInput{}, &out, &logs, testConfig(server))
	if code != 1 || requests.Load() != 1 {
		t.Fatalf("exit=%d requests=%d logs=%s", code, requests.Load(), logs.String())
	}
}

func TestTimeoutIncludesReadingResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[["original","timestamp","statuscode","mimetype"],["https://example.com/a","-","200","text/html"],`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	var out, logs bytes.Buffer
	code := run(t.Context(), []string{"-verbose", "-timeout", "50ms", "-retries", "0", "example.com"}, unreadableInput{}, &out, &logs, testConfig(server))
	if code != 1 || out.String() != "https://example.com/a\n" || !strings.Contains(logs.String(), "deadline exceeded") || !strings.Contains(logs.String(), "elapsed=") {
		t.Fatalf("exit=%d out=%q logs=%s", code, out.String(), logs.String())
	}
}
