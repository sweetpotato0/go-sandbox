// Command sandbox-net is the internal Linux nsjail network launcher.
package main

import (
	"fmt"
	"os"

	"github.com/sweetpotato0/go-sandbox/internal/netlaunch"
)

func main() {
	if err := netlaunch.Launch(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "sandbox-net:", err)
		os.Exit(125)
	}
}
