package main

import (
	_ "embed"
	"os"
	"strings"

	"github.com/SuperMarioYL/tryfirst/internal/cli"
)

//go:embed VERSION
var version string

func main() {
	cli.SetVersion(strings.TrimSpace(version))
	os.Exit(cli.Main(os.Args[1:]))
}
