// Command deferra is the Deferra service and its command line.
package main

import (
	"os"

	"github.com/A01L/Deferra/internal/cli"
)

// version is set at build time: -ldflags "-X main.version=1.0.0"
var version = "dev"

func main() {
	os.Exit(cli.Main(version, os.Args[1:]))
}
