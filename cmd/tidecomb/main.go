package main

import (
	"fmt"
	"os"

	"github.com/tidecomb/tidecomb-server/internal/cli"
)

func main() {
	if err := cli.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "tidecomb:", err)
		os.Exit(1)
	}
}
