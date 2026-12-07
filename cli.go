package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type options struct {
	noSubs    bool
	jsonl     bool
	dates     bool
	verbose   bool
	from      string
	to        string
	status    string
	mime      string
	userAgent string
	limit     int
	retries   int
	timeout   time.Duration
	delay     time.Duration
	targets   []string
}

type runConfig struct {
	terminal bool
	endpoint string
	client   *http.Client
	now      func() time.Time
	wait     func(context.Context, time.Duration) error
}

func run(ctx context.Context, args []string, input io.Reader, output, diagnostics io.Writer, cfg runConfig) int {
	if ctx.Err() != nil {
		fmt.Fprintln(diagnostics, "waybackurls: Interrupted. Results may be incomplete.")
		return 130
	}
	opts, done, err := parseOptions(args, input, output, cfg.terminal)
	if ctx.Err() != nil {
		fmt.Fprintln(diagnostics, "waybackurls: Interrupted. Results may be incomplete.")
		return 130
	}
	if err != nil {
		fmt.Fprintf(diagnostics, "waybackurls: %v\nUse waybackurls -h for usage.\n", err)
		return 2
	}
	if done {
		return 0
	}
	level := slog.LevelInfo
	if opts.verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(diagnostics, &slog.HandlerOptions{Level: level}))
	fetch := newArchiveClient(opts, logger, cfg)
	writer := newResultWriter(output, opts)
	started := time.Now()
	completion, code, finished := "complete", 0, 0
	endpoint := cfg.endpoint
	if endpoint == "" {
		endpoint = waybackEndpoint
	}
	for _, target := range opts.targets {
		err := discover(ctx, fetch, endpoint, target, opts, writer)
		if err == nil {
			finished++
			continue
		}
		if ctx.Err() != nil {
			logger.Warn("Interrupted. Results may be incomplete.", "target", target)
			completion, code = "interrupted", 130
			break
		}
		if errors.Is(err, errLimitReached) {
			if code == 0 {
				completion = "limited"
			}
			break
		}
		completion, code = "failed", 1
		var writeErr *outputError
		if errors.As(err, &writeErr) {
			if errors.Is(err, syscall.EPIPE) {
				return 141
			}
			logger.Error("Output failed. Results are incomplete. Check the destination and rerun.", "error", err)
			break
		}
		attrs := []any{"source", "wayback", "target", target, "error", err}
		var failure *archiveError
		if errors.As(err, &failure) {
			if failure.status != 0 {
				attrs = append(attrs, "status", failure.status)
			} else {
				attrs = append(attrs, "kind", "transport")
			}
			if failure.excerpt != "" {
				attrs = append(attrs, "detail", failure.excerpt)
			}
			if failure.hasRetryAfter {
				attrs = append(attrs, "retry_after", failure.retryHeader)
			}
		}
		logger.Error("Archive search failed. Results are incomplete.", attrs...)
		if failure != nil && failure.stop {
			break
		}
	}
	logger.Info("Search finished.", "completion", completion, "targets", len(opts.targets),
		"completed_targets", finished, "urls", writer.count, "requests", fetch.requests,
		"retries", fetch.retried, "elapsed", time.Since(started).Round(time.Millisecond))
	return code
}

func parseOptions(args []string, input io.Reader, output io.Writer, terminal bool) (options, bool, error) {
	var opts options
	var showVersion bool
	fs := flag.NewFlagSet("waybackurls", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&opts.noSubs, "no-subs", false, "search the exact hostname, excluding www and other subdomains")
	fs.BoolVar(&opts.jsonl, "jsonl", false, "write one JSON object per unique URL")
	fs.BoolVar(&opts.dates, "dates", false, "prefix URLs with the selected capture date in RFC3339")
	fs.BoolVar(&opts.verbose, "verbose", false, "log requests, pagination, timings, and retries to stderr")
	fs.StringVar(&opts.from, "from", "", "first capture date, inclusive (YYYY or YYYYMMDD)")
	fs.StringVar(&opts.to, "to", "", "last capture date, inclusive (YYYY or YYYYMMDD)")
	fs.StringVar(&opts.status, "status", "", "allowed archived HTTP status codes, comma separated (200,301)")
	fs.StringVar(&opts.mime, "mime", "", "exact archived MIME type (text/html)")
	fs.StringVar(&opts.userAgent, "user-agent", "waybackurls/"+version, "descriptive HTTP User-Agent")
	fs.IntVar(&opts.limit, "limit", 0, "maximum unique URLs across all targets (0 means unlimited)")
	fs.IntVar(&opts.retries, "retries", 2, "additional attempts for temporary failures, excluding HTTP 429")
	fs.DurationVar(&opts.timeout, "timeout", time.Minute, "timeout for each attempt, including its response body")
	fs.DurationVar(&opts.delay, "delay", 3*time.Second, "minimum interval between request starts")
	fs.BoolVar(&showVersion, "version", false, "print the build version")
	printUsage := func() {
		fmt.Fprint(output, "waybackurls [flags] domain...\ncat domains.txt | waybackurls [flags]\n\nLists representative archived URLs. Flags precede domains.\nResults use stdout. Logs and completion summaries use stderr.\n\n")
		fs.SetOutput(output)
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
	}
	fs.Usage = func() {}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage()
			return opts, true, nil
		}
		return opts, false, err
	}
	if showVersion {
		_, err := fmt.Fprintln(output, "waybackurls "+version)
		return opts, true, err
	}
	if err := validateOptions(opts); err != nil {
		return opts, false, err
	}
	values := fs.Args()
	if len(values) == 0 {
		if terminal {
			return opts, false, errors.New("No domains supplied. Pass domains as arguments or pipe them on stdin.")
		}
		scanner := bufio.NewScanner(input)
		for scanner.Scan() {
			values = append(values, scanner.Text())
		}
		if err := scanner.Err(); err != nil {
			return opts, false, fmt.Errorf("Cannot read domains from stdin. Check the input and rerun: %w", err)
		}
	}
	seen := make(map[string]bool)
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			continue
		}
		target, err := normalizeTarget(value)
		if err != nil {
			return opts, false, fmt.Errorf("Invalid target %q. %w", value, err)
		}
		if !seen[target] {
			opts.targets = append(opts.targets, target)
			seen[target] = true
		}
	}
	if len(opts.targets) == 0 {
		return opts, false, errors.New("No domains supplied. Pass domains as arguments or pipe them on stdin.")
	}
	return opts, false, nil
}

func validateOptions(opts options) error {
	if opts.jsonl && opts.dates {
		return errors.New("-dates and -jsonl cannot be combined. JSONL already includes capture timestamps.")
	}
	if opts.limit < 0 || opts.retries < 0 {
		return errors.New("-limit and -retries must be zero or positive. Correct the values and rerun.")
	}
	if opts.timeout <= 0 || opts.delay <= 0 {
		return errors.New("-timeout and -delay must be positive durations. Use values such as 60s and 3s.")
	}
	if strings.TrimSpace(opts.userAgent) == "" || strings.ContainsAny(opts.userAgent, "\r\n") {
		return errors.New("Invalid User-Agent. Supply a nonempty tool name and version on one line.")
	}
	var start, end time.Time
	if opts.from != "" {
		value, err := dateBound(opts.from, false /* end */)
		if err != nil {
			return fmt.Errorf("Invalid -from date: %w", err)
		}
		start = value
	}
	if opts.to != "" {
		value, err := dateBound(opts.to, true /* end */)
		if err != nil {
			return fmt.Errorf("Invalid -to date: %w", err)
		}
		end = value
	}
	if !start.IsZero() && !end.IsZero() && start.After(end) {
		return errors.New("-from is later than -to. Supply an inclusive date range in chronological order.")
	}
	if opts.status != "" {
		for value := range strings.SplitSeq(opts.status, ",") {
			value = strings.TrimSpace(value)
			n, err := strconv.Atoi(value)
			if err != nil || len(value) != 3 || n < 100 || n > 599 {
				return errors.New("Invalid archived HTTP status. Use comma separated codes such as 200,301.")
			}
		}
	}
	return nil
}

func dateBound(value string, end bool) (time.Time, error) {
	layout := "20060102"
	if len(value) == 4 {
		layout = "2006"
	} else if len(value) != 8 {
		return time.Time{}, errors.New("use YYYY or YYYYMMDD, such as 2024 or 20240229")
	}
	date, err := time.Parse(layout, value)
	if err != nil || date.Year() < 1 {
		return time.Time{}, errors.New("use a valid calendar date in YYYY or YYYYMMDD format")
	}
	if end {
		if len(value) == 4 {
			date = date.AddDate(1 /* years */, 0 /* months */, 0 /* days */)
		} else {
			date = date.AddDate(0 /* years */, 0 /* months */, 1 /* days */)
		}
		date = date.Add(-time.Nanosecond)
	}
	return date, nil
}

func normalizeTarget(value string) (string, error) {
	value = strings.TrimSpace(value)
	parsed := value
	if !strings.Contains(parsed, "://") {
		parsed = "//" + parsed
	}
	u, err := url.Parse(parsed)
	if err != nil || (u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("Use a bare hostname or an HTTP or HTTPS origin.")
	}
	if u.User != nil || strings.Contains(u.Host, ":") {
		return "", errors.New("Use a hostname without credentials or a port.")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || strings.Contains(value, "#") {
		return "", errors.New("This command searches domains. Remove the path, query, or fragment.")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || strings.Contains(host, "..") {
		return "", errors.New("Supply a hostname such as example.com.")
	}
	for _, char := range host {
		if char > 127 {
			return "", errors.New("Unicode hostnames need their ASCII punycode spelling for this release.")
		}
		if !(char >= 'a' && char <= 'z') && !(char >= '0' && char <= '9') && char != '-' && char != '.' {
			return "", errors.New("Supply a hostname without wildcards or URL punctuation.")
		}
	}
	return host, nil
}
