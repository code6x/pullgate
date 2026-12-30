// Command brokenagent is a pullgate.exe that says its version and
// reads every config, but whose
// agent stops at once: the broken release of the tests of /update.
package main

import (
	"fmt"
	"os"
)

var version = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println("pullgate", version)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "check-configs" {
		fmt.Println("ok")
		return
	}
	os.Exit(1)
}
