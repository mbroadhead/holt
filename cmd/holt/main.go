package main

import (
	"fmt"
	"os"

	"github.com/mbroadhead/holt/internal/cli"
	"github.com/mbroadhead/holt/internal/envexec"
)

func main() {
	// Inside a container, before anything that reads holt's host state.
	if len(os.Args) > 1 && os.Args[1] == envexec.Command {
		err := envexec.Main(os.Args[2:])
		fmt.Fprintln(os.Stderr, "holt "+envexec.Command+":", err)
		os.Exit(127)
	}
	if err := cli.Execute(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "holt:", err)
		os.Exit(1)
	}
}
