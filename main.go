// Command g10kng deploys Puppet environments from r10k.yaml into atomic slots.
package main

import (
	"fmt"
	"os"

	"github.com/IUCLabs/g10kng/internal/cli"
)

var version = "dev"

func main() {
	if err := cli.NewRootCmd(version).Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "g10kng:", err)
		os.Exit(1)
	}
}
