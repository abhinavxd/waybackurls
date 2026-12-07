package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	maxRetryWait = 30 * time.Second
	maxDuration  = time.Duration(1<<63 - 1)
)

type archiveError struct {
	err           error
	status        int
	stop          bool
	temporary     bool
	retryAfter    time.Duration
	hasRetryAfter bool
	retryHeader   string
	excerpt       string
}

type archiveClient struct {
	client    *http.Client
	opts      options
	logger    *slog.Logger
	now       func() time.Time
	wait      func(context.Context, time.Duration) error
	lastStart time.Time
	requests  int
	retried   int
}

func newArchiveClient(opts options, logger *slog.Logger, cfg runConfig) *archiveClient {
	client := &http.Client{}
	if cfg.client != nil {
		copy := *cfg.client
		client = &copy
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	now, wait := cfg.now, cfg.wait
	if now == nil {
		now = time.Now
	}
	if wait == nil {
		wait = waitContext
	}
	return &archiveClient{client: client, opts: opts, logger: logger, now: now, wait: wait}
}

func (e *archiveError) Error() string {
	switch e.status {
	case http.StatusTooManyRequests:
		if e.hasRetryAfter {
			return fmt.Sprintf("Wayback rejected the request (HTTP 429). Pause all Wayback requests. Retry-After: %s.", e.retryHeader)
		}
		return "Wayback rejected the request (HTTP 429). No retry time was provided. Pause requests and check your User-Agent before retrying."
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Sprintf("Wayback denied access (HTTP %d). Check service access and your User-Agent before retrying.", e.status)
	case http.StatusOK:
		return fmt.Sprintf("Wayback returned invalid archive data. Retry later or inspect the response with curl: %v", e.err)
	case 0:
		return fmt.Sprintf("Archive connection failed. Check connectivity or retry later: %v", e.err)
	default:
		return fmt.Sprintf("Wayback returned HTTP %d. Retry later or inspect the service response.", e.status)
	}
}

func (e *archiveError) Unwrap() error { return e.err }

func (f *archiveClient) page(ctx context.Context, target, address string, page int, consume func(io.Reader) (pageResult, error)) (pageResult, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return pageResult{}, err
		}
		if !f.lastStart.IsZero() {
			if err := f.waitUntil(ctx, f.lastStart.Add(f.opts.delay)); err != nil {
				return pageResult{}, err
			}
		}
		f.lastStart = f.now()
		f.requests++
		if attempt > 0 {
			f.retried++
		}
		f.logger.Debug("Requesting archive records.", "source", "wayback", "target", target,
			"page", page, "attempt", attempt+1, "url", address)
		result, err := f.attempt(ctx, address, consume)
		elapsed := f.now().Sub(f.lastStart)
		attrs := []any{"target", target, "page", page, "attempt", attempt + 1, "elapsed", elapsed,
			"records", result.records}
		if err == nil || errors.Is(err, errLimitReached) {
			f.logger.Debug("Archive response received.", append(attrs, "status", http.StatusOK)...)
			return result, err
		}
		var failure *archiveError
		if errors.As(err, &failure) {
			if failure.status != 0 {
				attrs = append(attrs, "status", failure.status)
			} else {
				attrs = append(attrs, "kind", "transport")
			}
		}
		f.logger.Debug("Archive request failed.", append(attrs, "error", err)...)
		if failure == nil || !failure.temporary || attempt >= f.opts.retries || ctx.Err() != nil {
			return result, err
		}
		delay := 3 * time.Second * time.Duration(1<<min(attempt, 4))
		if failure.hasRetryAfter {
			delay = max(delay, failure.retryAfter)
		}
		if delay > maxRetryWait {
			return result, fmt.Errorf("Automatic retry wait exceeds 30s. Pause requests and retry later. %w", err)
		}
		f.logger.Warn("Archive request failed temporarily. Waiting before retrying.", "source", "wayback",
			"target", target, "attempt", attempt+1, "wait", delay, "error", err)
		if err := f.wait(ctx, delay); err != nil {
			return result, err
		}
	}
}

func (f *archiveClient) attempt(ctx context.Context, address string, consume func(io.Reader) (pageResult, error)) (pageResult, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, f.opts.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, address, nil /* body */)
	if err != nil {
		return pageResult{}, &archiveError{err: err}
	}
	req.Header.Set("User-Agent", f.opts.userAgent)
	res, err := f.client.Do(req)
	if err != nil {
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err
		}
		return pageResult{}, &archiveError{err: err, temporary: temporaryTransportError(err)}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return pageResult{}, f.responseError(res)
	}
	if strings.Contains(strings.ToLower(res.Header.Get("Content-Type")), "text/html") {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return pageResult{}, &archiveError{status: res.StatusCode, err: errors.New("HTML was returned instead of CDX JSON"), excerpt: cleanExcerpt(raw)}
	}
	result, err := consume(res.Body)
	if err != nil {
		var writeErr *outputError
		if errors.Is(err, errLimitReached) || errors.As(err, &writeErr) {
			return result, err
		}
		return result, &archiveError{status: res.StatusCode, err: err,
			temporary: errors.Is(err, io.ErrUnexpectedEOF) || temporaryTransportError(err)}
	}
	return result, nil
}

func (f *archiveClient) responseError(res *http.Response) *archiveError {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	header := res.Header.Get("Retry-After")
	delay, valid := parseRetryAfter(header, f.now())
	return &archiveError{
		status: res.StatusCode, stop: res.StatusCode == 429 || res.StatusCode == 401 || res.StatusCode == 403,
		temporary:  res.StatusCode == 500 || res.StatusCode == 502 || res.StatusCode == 503 || res.StatusCode == 504,
		retryAfter: delay, hasRetryAfter: valid, retryHeader: header, excerpt: cleanExcerpt(raw),
	}
}

func (f *archiveClient) waitUntil(ctx context.Context, due time.Time) error {
	if delay := due.Sub(f.now()); delay > 0 {
		return f.wait(ctx, delay)
	}
	return ctx.Err()
}

func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func temporaryTransportError(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return false
	}
	var dns *net.DNSError
	if errors.As(err, &dns) && dns.IsNotFound {
		return false
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

// Parse either delta seconds or an absolute HTTP date without overflowing duration values.
func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseUint(value, 10 /* base */, 64 /* bitSize */); err == nil {
		if seconds > uint64(maxDuration/time.Second) {
			return maxDuration, true
		}
		return time.Duration(seconds) * time.Second, true
	}
	date, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	return max(0, date.Sub(now)), true
}

func cleanExcerpt(raw []byte) string {
	text := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, string(raw))
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	return string(runes[:min(len(runes), 200)])
}
