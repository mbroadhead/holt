package main

import (
	"fmt"
	"os"

	"github.com/mbroadhead/holt/internal/cli"
)

func main() {
	if err := cli.Execute(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "holt:", err)
		os.Exit(1)
	}
}
