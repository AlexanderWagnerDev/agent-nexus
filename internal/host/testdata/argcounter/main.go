// Command argcounter prints the argument boundaries it received, so a shim test
// can prove that a .cmd launcher forwards one argument per value.
package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	args := os.Args[1:]
	var b strings.Builder
	fmt.Fprintf(&b, "argc=%d", len(args))
	for i, arg := range args {
		fmt.Fprintf(&b, " [%d]=%q", i, arg)
	}
	fmt.Println(b.String())
}
