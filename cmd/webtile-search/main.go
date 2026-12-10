// Command webtile-search runs the Webtile Search CLI, shared local HTTP/Unix daemon,
// and native MCP server.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/webtile-oss/search/cmd/webtile-search/cli"
	"github.com/webtile-oss/search/internal/app"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rt := app.NewRuntime()
	code := cli.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, rt)
	os.Exit(code)
}
