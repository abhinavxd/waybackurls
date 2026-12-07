package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

type failedWriter struct {
	err error
}

type unreadableInput struct{}

func (w failedWriter) Write(_ []byte) (int, error) { return 0, w.err }

func (unreadableInput) Read(_ []byte) (int, error) { panic("input must not be read") }

func TestRunPaginationAndFilters(t *testing.T) {
	const token = "com,example)/a 20240101000001!%2C+"
	var mu sync.Mutex
	var queries []url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		mu.Unlock()
		if r.Header.Get("User-Agent") != "waybackurls/"+version {
			t.Errorf("User-Agent = %q", r.Header.Get("User-Agent"))
		}
		a := testRow("https://example.com/a")
		switch {
		case r.URL.Query().Get("url") == "example.org":
			fmt.Fprint(w, testPage([][]string{a}, "" /* resume */))
		case r.URL.Query().Get("resumeKey") == token:
			fmt.Fprint(w, testPage([][]string{a, testRow("https://example.com/c")}, "" /* resume */))
		default:
			fmt.Fprint(w, testPage([][]string{a, testRow("https://example.com/b?x=1&y=2")}, token))
		}
	}))
	defer server.Close()
	var out, logs bytes.Buffer
	args := []string{"-jsonl", "-status", "200,301", "-mime", "image/svg+xml", "-from", "2020", "-to", "20240101", "example.com", "example.org"}
	if code := run(t.Context(), args, unreadableInput{}, &out, &logs, testConfig(server)); code != 0 {
		t.Fatalf("exit %d: %s", code, logs.String())
	}
	var records []capture
	for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
		var record capture
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	if len(records) != 3 || records[1].URL != "https://example.com/b?x=1&y=2" || records[0].Source != "wayback" {
		t.Fatalf("records = %+v", records)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(queries) != 3 || queries[1].Get("resumeKey") != token {
		t.Fatalf("queries = %v", queries)
	}
	for _, query := range queries {
		if query.Get("from") != "2020" || query.Get("to") != "20240101" || query.Get("matchType") != "domain" {
			t.Errorf("query = %v", query)
		}
		filters := query["filter"]
		if len(filters) != 2 || !slices.Contains(filters, "statuscode:^(?:200|301)$") || !slices.Contains(filters, `mimetype:^image/svg\+xml$`) {
			t.Errorf("filters = %v", filters)
		}
	}
	if !strings.Contains(logs.String(), "completion=complete") || !strings.Contains(logs.String(), "urls=3") || strings.Contains(logs.String(), "level=DEBUG") {
		t.Fatalf("logs = %s", logs.String())
	}
}

func TestRunExactHostnameScope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		expected := `original:(?i)^https?://example\.com(?::[0-9]+)?(?:[/?#].*)?$`
		if query.Get("matchType") != "host" || !slices.Contains(query["filter"], expected) {
			t.Errorf("exact hostname query = %v", query)
		}
		rows := [][]string{testRow("https://www.example.com/a"), testRow("http://EXAMPLE.com:80/a"), testRow("https://blog.example.com/a"), testRow("https://example.com.evil.net/a"), testRow("https://example.com/b")}
		fmt.Fprint(w, testPage(rows, "" /* resume */))
	}))
	defer server.Close()
	var out, logs bytes.Buffer
	code := run(t.Context(), []string{"-no-subs", "example.com"}, unreadableInput{}, &out, &logs, testConfig(server))
	if code != 0 || out.String() != "http://EXAMPLE.com:80/a\nhttps://example.com/b\n" {
		t.Fatalf("exit %d, out=%q, logs=%s", code, out.String(), logs.String())
	}
}

func TestInvalidInputSendsNoRequests(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, "[]")
	}))
	defer server.Close()
	cases := []struct {
		name  string
		args  []string
		input string
	}{
		{name: "path", args: []string{"https://example.com/about"}},
		{name: "reversed dates", args: []string{"-from", "2025", "-to", "2024", "example.com"}},
		{name: "invalid calendar", args: []string{"-from", "20230229", "example.com"}},
		{name: "invalid status", args: []string{"-status", "200,", "example.com"}},
		{name: "negative limit", args: []string{"-limit", "-1", "example.com"}},
		{name: "zero timeout", args: []string{"-timeout", "0s", "example.com"}},
		{name: "empty agent", args: []string{"-user-agent", "", "example.com"}},
		{name: "conflicting output", args: []string{"-jsonl", "-dates", "example.com"}},
		{name: "unknown flag", args: []string{"-unknown"}},
		{name: "empty stdin", input: "\n  \n"},
		{name: "late invalid input", input: "example.com\nhttps://example.org/path\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, logs bytes.Buffer
			code := run(t.Context(), tc.args, strings.NewReader(tc.input), &out, &logs, testConfig(server))
			if code != 2 || out.Len() != 0 || logs.Len() == 0 {
				t.Fatalf("exit %d out=%q logs=%q", code, out.String(), logs.String())
			}
		})
	}
	if requests.Load() != 0 {
		t.Fatalf("invalid input sent %d requests", requests.Load())
	}
}

func TestInputNormalizationAndDates(t *testing.T) {
	var targets []string
	opts, done, err := parseOptions([]string{"-from", "20241231", "-to", "2024"}, strings.NewReader(" EXAMPLE.com. \nhttps://example.com/\n\nhttps://Blog.Example.com/\nxn--bcher-kva.de\n"), io.Discard, false /* terminal */)
	if err != nil || done {
		t.Fatalf("parse: %v, done=%v", err, done)
	}
	targets = opts.targets
	if !slices.Equal(targets, []string{"example.com", "blog.example.com", "xn--bcher-kva.de"}) {
		t.Fatalf("targets = %v", targets)
	}
}

func TestRunFailureBoundaries(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		header   string
		requests int32
		message  string
	}{
		{name: "rate limited", status: 429, body: "<html>Too many requests</html>", header: "120", requests: 1, message: "Retry-After: 120"},
		{name: "rate limited without delay", status: 429, requests: 1, message: "No retry time was provided"},
		{name: "unauthorized", status: 401, requests: 1, message: "denied access"},
		{name: "forbidden", status: 403, requests: 1, message: "denied access"},
		{name: "bad target", status: 400, requests: 2, message: "HTTP 400"},
		{name: "HTML success", status: 200, body: "<html>Temporarily offline</html>", requests: 2, message: "invalid archive data"},
		{name: "invalid JSON success", status: 200, body: `{"error":"offline"}`, requests: 2, message: "invalid archive data"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			var out, logs bytes.Buffer
			code := run(t.Context(), []string{"example.com", "example.org"}, unreadableInput{}, &out, &logs, testConfig(server))
			if code != 1 || out.Len() != 0 || requests.Load() != tc.requests || !strings.Contains(logs.String(), tc.message) || !strings.Contains(logs.String(), "completion=failed") {
				t.Fatalf("exit=%d requests=%d out=%q logs=%s", code, requests.Load(), out.String(), logs.String())
			}
		})
	}
}

func TestRunEmptyAndLimitedResults(t *testing.T) {
	for _, limited := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if limited {
				fmt.Fprint(w, testPage([][]string{testRow("https://example.com/a"), testRow("https://example.com/b")}, "" /* resume */))
			} else {
				fmt.Fprint(w, "[]")
			}
		}))
		args := []string{"example.com"}
		expected := "completion=complete"
		if limited {
			args = []string{"-limit", "1", "example.com", "example.org"}
			expected = "completion=limited"
		}
		var out, logs bytes.Buffer
		code := run(t.Context(), args, unreadableInput{}, &out, &logs, testConfig(server))
		server.Close()
		if code != 0 || !strings.Contains(logs.String(), expected) || (limited && out.String() != "https://example.com/a\n") {
			t.Fatalf("limited=%v exit=%d out=%q logs=%s", limited, code, out.String(), logs.String())
		}
	}
}

func TestLimitDoesNotHideEarlierFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("url") == "example.com" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, testPage([][]string{testRow("https://example.org/a")}, "" /* resume */))
	}))
	defer server.Close()
	var out, logs bytes.Buffer
	code := run(t.Context(), []string{"-retries", "0", "-limit", "1", "example.com", "example.org"}, unreadableInput{}, &out, &logs, testConfig(server))
	if code != 1 || out.String() != "https://example.org/a\n" || !strings.Contains(logs.String(), "completion=failed") {
		t.Fatalf("exit=%d out=%q logs=%s", code, out.String(), logs.String())
	}
}

func TestOutputFailureStopsRemainingTargets(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
	}{{err: syscall.EPIPE, code: 141}, {err: errors.New("disk full"), code: 1}} {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			fmt.Fprint(w, testPage([][]string{testRow("https://example.com/a")}, "" /* resume */))
		}))
		var logs bytes.Buffer
		code := run(t.Context(), []string{"example.com", "example.org"}, unreadableInput{}, failedWriter{err: tc.err}, &logs, testConfig(server))
		server.Close()
		if code != tc.code || requests.Load() != 1 {
			t.Fatalf("error=%v exit=%d requests=%d logs=%s", tc.err, code, requests.Load(), logs.String())
		}
	}
}

func TestCancellationStopsRequests(t *testing.T) {
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	go func() {
		select {
		case <-started:
			cancel()
		case <-ctx.Done():
		}
	}()
	var out, logs bytes.Buffer
	code := run(ctx, []string{"example.com", "example.org"}, unreadableInput{}, &out, &logs, testConfig(server))
	if code != 130 || !strings.Contains(logs.String(), "completion=interrupted") {
		t.Fatalf("exit=%d logs=%s", code, logs.String())
	}
}

func testConfig(server *httptest.Server) runConfig {
	clock := newTestClock()
	return runConfig{endpoint: server.URL, client: server.Client(), now: clock.Now, wait: clock.Wait}
}

func testRow(address string) []string {
	return []string{address, "20240101010203", "200", "text/html"}
}

func testPage(rows [][]string, resume string) string {
	data := [][]string{{"original", "timestamp", "statuscode", "mimetype"}}
	data = append(data, rows...)
	if resume != "" {
		data = append(data, []string{}, []string{resume})
	}
	raw, err := json.Marshal(data)
	if err != nil {
		panic(err)
	}
	return string(raw)
}
