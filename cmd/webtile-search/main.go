// Command webtile-search runs the Webtile Search CLI, HTTP server, and native MCP server.
package main

import (
	"fmt"
	"os"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/version"
)

func main() {
	fmt.Printf("%s %s\n", brand.BinaryName, version.Version)
	os.Exit(0)
}
