package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadWaybackPageColumnOrderAndNullMetadata(t *testing.T) {
	body := `[["mimetype","original","statuscode","timestamp"],["-","https://example.com/a","-","-"],["text/html","http://example.com/b","301","20240101010203"],[],["token%2C+value"]]`
	var records []capture
	result, err := readWaybackPage(strings.NewReader(body), func(record capture) error {
		records = append(records, record)
		return nil
	})
	if err != nil || result.resume != "token%2C+value" || result.records != 2 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if records[0].Timestamp != nil || records[0].Status != nil || records[0].MIME != nil {
		t.Fatalf("unknown metadata = %+v", records[0])
	}
	if records[1].Timestamp.Format("2006-01-02T15:04:05Z07:00") != "2024-01-01T01:02:03Z" || *records[1].Status != 301 {
		t.Fatalf("parsed metadata = %+v", records[1])
	}
}

func TestReadWaybackPageRejectsInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "missing columns", body: `[["original","timestamp"],["https://example.com/","20240101000000"]]`},
		{name: "wrong row size", body: `[["original","timestamp","statuscode","mimetype"],["a","b"]]`},
		{name: "row after token", body: `[["original","timestamp","statuscode","mimetype"],[],["token"],["https://example.com/","-","200","text/html"]]`},
		{name: "extra response", body: `[] []`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := readWaybackPage(strings.NewReader(tc.body), func(capture) error { return nil }); err == nil {
				t.Fatal("accepted invalid CDX response")
			}
		})
	}
}

func TestTruncatedPageDoesNotCommitResumeToken(t *testing.T) {
	body := `[["original","timestamp","statuscode","mimetype"],["https://example.com/a","-","200","text/html"],[],["token"]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("resumeKey") {
			t.Error("advanced continuation after an incomplete page")
		}
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	var out, logs bytes.Buffer
	code := run(t.Context(), []string{"example.com"}, unreadableInput{}, &out, &logs, testConfig(server))
	if code != 1 || out.String() != "https://example.com/a\n" || !strings.Contains(logs.String(), "requests=3") {
		t.Fatalf("exit=%d out=%q logs=%s", code, out.String(), logs.String())
	}
}

func TestRepeatedResumeTokenFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, testPage([][]string{testRow("https://example.com/a")}, "repeat"))
	}))
	defer server.Close()
	var out, logs bytes.Buffer
	code := run(t.Context(), []string{"example.com"}, unreadableInput{}, &out, &logs, testConfig(server))
	if code != 1 || !strings.Contains(logs.String(), "repeated a continuation token") || !strings.Contains(logs.String(), "requests=2") {
		t.Fatalf("exit=%d out=%q logs=%s", code, out.String(), logs.String())
	}
}
