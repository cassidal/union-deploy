package main

import (
	"os"

	"uniondeploy/internal/cli"
)

func main() {
	os.Exit(cli.Run("union-agent", os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
