// Command helper is the small program the operator runs inside the pods it
// starts for an environment. See internal/helper.
package main

import (
	"os"

	"github.com/farther-shore/kubernetes-environments/internal/helper"
)

func main() { os.Exit(helper.Main(os.Args[1:], os.Stdout, os.Stderr)) }
