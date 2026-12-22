// gh-ciwait is a GitHub CLI extension that finds what keeps pull requests waiting for CI.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/victorgxn/gh-ciwait/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Main(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}
