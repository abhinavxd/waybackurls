package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

var errLimitReached = errors.New("requested URL limit reached")

type capture struct {
	URL       string     `json:"url"`
	Source    string     `json:"source"`
	Timestamp *time.Time `json:"timestamp"`
	Status    *int       `json:"status"`
	MIME      *string    `json:"mime"`
}

type outputError struct {
	err error
}

type resultWriter struct {
	output io.Writer
	opts   options
	seen   map[string]bool
	count  int
}

func newResultWriter(output io.Writer, opts options) *resultWriter {
	return &resultWriter{output: output, opts: opts, seen: make(map[string]bool)}
}

func (e *outputError) Error() string { return e.err.Error() }

func (e *outputError) Unwrap() error { return e.err }

func (w *resultWriter) emit(record capture) error {
	if w.seen[record.URL] {
		return nil
	}
	var line []byte
	if w.opts.jsonl {
		encoded, err := json.Marshal(record)
		if err != nil {
			return &outputError{err: err}
		}
		line = append(encoded, '\n')
	} else if w.opts.dates {
		stamp := "-"
		if record.Timestamp != nil {
			stamp = record.Timestamp.Format(time.RFC3339)
		}
		line = []byte(stamp + " " + record.URL + "\n")
	} else {
		line = []byte(record.URL + "\n")
	}
	written, err := w.output.Write(line)
	if err == nil && written != len(line) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return &outputError{err: fmt.Errorf("write result: %w", err)}
	}
	w.seen[record.URL] = true
	w.count++
	if w.opts.limit > 0 && w.count >= w.opts.limit {
		return errLimitReached
	}
	return nil
}
