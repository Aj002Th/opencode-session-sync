package main

import (
	"os"

	"github.com/Aj002Th/opencode-session-sync/internal/cli"
)

func main() {
	os.Exit(cli.Execute(os.Args[1:], os.Stdout, os.Stderr))
}
