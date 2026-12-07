package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestOutputFormatsAndFirstCaptureMetadata(t *testing.T) {
	first, err := decodeCapture([]string{"original", "timestamp", "statuscode", "mimetype"}, testRow("https://example.com/a?x=1&y=2"))
	if err != nil {
		t.Fatal(err)
	}
	second := first
	changed := 301
	second.Status = &changed
	for _, opts := range []options{{}, {jsonl: true}, {dates: true}} {
		var out bytes.Buffer
		writer := newResultWriter(&out, opts)
		if err := writer.emit(first); err != nil {
			t.Fatal(err)
		}
		if err := writer.emit(second); err != nil {
			t.Fatal(err)
		}
		if writer.count != 1 || strings.Count(out.String(), "\n") != 1 {
			t.Fatalf("duplicate output: %q", out.String())
		}
		if opts.jsonl {
			var decoded capture
			if err := json.Unmarshal(out.Bytes(), &decoded); err != nil || *decoded.Status != 200 {
				t.Fatalf("JSONL=%s err=%v", out.String(), err)
			}
		} else if opts.dates && !strings.HasPrefix(out.String(), "2024-01-01T01:02:03Z ") {
			t.Fatalf("date output = %s", out.String())
		} else if !opts.dates && out.String() != first.URL+"\n" {
			t.Fatalf("URL text changed: %q", out.String())
		}
	}
}
