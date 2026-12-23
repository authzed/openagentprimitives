package main

import (
	"github.com/authzed/openagentprimitives/images/codecovbot-tool/internal/cli"
	"os"
)

func main() {
	if err := cli.NewCmd().Execute(); err != nil {
		os.Exit(1)
	}
}
