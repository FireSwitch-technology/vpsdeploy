package main

import (
	"fmt"
	"os"

	"github.com/FireSwitch-technology/vpsdeploy/internal/cli"
)

var version = "dev"

func main() {
	if version != "dev" {
		cli.Version = version
	}
	if err := cli.Run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
