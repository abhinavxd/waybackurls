package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	waybackEndpoint = "https://web.archive.org/cdx/search/cdx"
	pageLimit       = 1000
)

type pageResult struct {
	resume  string
	records int
}

func discover(ctx context.Context, client *archiveClient, endpoint, target string, opts options, output *resultWriter) error {
	base, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("Invalid archive endpoint: %w", err)
	}
	query := waybackQuery(target, opts)
	tokens := make(map[string]bool)
	for page := 1; ; page++ {
		limit := pageLimit
		if opts.limit > 0 {
			limit = min(limit, opts.limit-output.count)
		}
		query.Set("limit", strconv.Itoa(limit))
		base.RawQuery = query.Encode()
		result, err := client.page(ctx, target, base.String(), page, func(body io.Reader) (pageResult, error) {
			return readWaybackPage(body, func(record capture) error {
				if opts.noSubs {
					u, err := url.Parse(record.URL)
					if err != nil || !strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), target) {
						return nil
					}
				}
				return output.emit(record)
			})
		})
		if err != nil {
			return err
		}
		if result.resume == "" {
			return nil
		}
		if tokens[result.resume] {
			return errors.New("Wayback repeated a continuation token. Results are incomplete. Retry later.")
		}
		tokens[result.resume] = true
		query.Set("resumeKey", result.resume)
	}
}

func waybackQuery(target string, opts options) url.Values {
	query := url.Values{
		"url": {target}, "matchType": {"domain"}, "output": {"json"},
		"fl": {"original,timestamp,statuscode,mimetype"}, "collapse": {"urlkey"}, "showResumeKey": {"true"},
	}
	if opts.noSubs {
		query.Set("matchType", "host")
		query.Add("filter", `original:(?i)^https?://`+regexp.QuoteMeta(target)+`(?::[0-9]+)?(?:[/?#].*)?$`)
	}
	if opts.from != "" {
		query.Set("from", opts.from)
	}
	if opts.to != "" {
		query.Set("to", opts.to)
	}
	if opts.status != "" {
		codes := strings.Split(opts.status, ",")
		for i := range codes {
			codes[i] = strings.TrimSpace(codes[i])
		}
		query.Add("filter", "statuscode:^(?:"+strings.Join(codes, "|")+")$")
	}
	if opts.mime != "" {
		query.Add("filter", "mimetype:^"+regexp.QuoteMeta(opts.mime)+"$")
	}
	return query
}

// Stream capture rows and accept continuation metadata only after a complete JSON response.
func readWaybackPage(body io.Reader, emit func(capture) error) (pageResult, error) {
	var result pageResult
	decoder := json.NewDecoder(body)
	opening, err := decoder.Token()
	if err != nil {
		return result, fmt.Errorf("read CDX array: %w", err)
	}
	if opening != json.Delim('[') {
		return result, errors.New("expected a CDX JSON array")
	}
	var columns []string
	if decoder.More() {
		if err := decoder.Decode(&columns); err != nil {
			return result, pageDecodeError(err)
		}
		for _, required := range []string{"original", "timestamp", "statuscode", "mimetype"} {
			if !slices.Contains(columns, required) {
				return result, fmt.Errorf("CDX response is missing the %s column", required)
			}
		}
	}
	separator := false
	for decoder.More() {
		var row []string
		if err := decoder.Decode(&row); err != nil {
			return result, pageDecodeError(err)
		}
		if len(row) == 0 && result.resume == "" {
			separator = true
			continue
		}
		if len(row) == 1 && result.resume == "" && row[0] != "" {
			result.resume = row[0]
			continue
		}
		if result.resume != "" || separator || len(row) != len(columns) {
			return result, errors.New("invalid CDX capture row or continuation metadata")
		}
		record, err := decodeCapture(columns, row)
		if err != nil {
			return result, err
		}
		result.records++
		if err := emit(record); err != nil {
			return result, err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return result, pageDecodeError(err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return result, errors.New("unexpected JSON after the CDX response")
		}
		return result, fmt.Errorf("invalid data after the CDX response: %w", err)
	}
	return result, nil
}

func decodeCapture(columns, row []string) (capture, error) {
	record := capture{Source: "wayback"}
	for i, column := range columns {
		value := row[i]
		switch column {
		case "original":
			if value == "" || strings.ContainsAny(value, "\r\n\x00") {
				return record, errors.New("CDX capture contains an invalid URL")
			}
			record.URL = value
		case "timestamp":
			if value != "" && value != "-" {
				stamp, err := time.Parse("20060102150405", value)
				if err != nil {
					return record, fmt.Errorf("invalid CDX capture timestamp %q", value)
				}
				record.Timestamp = &stamp
			}
		case "statuscode":
			if value != "" && value != "-" {
				status, err := strconv.Atoi(value)
				if err != nil || status < 100 || status > 599 {
					return record, fmt.Errorf("invalid CDX archived status %q", value)
				}
				record.Status = &status
			}
		case "mimetype":
			if value != "" && value != "-" {
				record.MIME = &value
			}
		}
	}
	return record, nil
}

func pageDecodeError(err error) error {
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("incomplete or invalid CDX response: %w", err)
}
