package main

import (
	"fmt"
	"os"

	"github.com/mbroadhead/holt/internal/cli"
)

func main() {
	if err := cli.Root().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "holt:", err)
		os.Exit(1)
	}
}
