package main

import (
	"context"
	"os"
	"os/signal"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	stopRead := context.AfterFunc(ctx, func() { _ = os.Stdin.Close() })
	info, err := os.Stdin.Stat()
	terminal := err == nil && info.Mode()&os.ModeCharDevice != 0
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, runConfig{terminal: terminal})
	stopRead()
	stop()
	os.Exit(code)
}
