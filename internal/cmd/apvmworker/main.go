// apvmworker is the signed, private Desktop supervisor/VM helper executable.
package main

import (
	"flag"
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/platform/desktopvm/vz"
	"os"
)

func run(args []string) error {
	fs := flag.NewFlagSet("apvmworker", flag.ContinueOnError)
	role := fs.String("role", "", "supervisor, helper, or recovery")
	launch := fs.String("launch", "", "private host launch record")
	if e := fs.Parse(args); e != nil {
		return e
	}
	if fs.NArg() != 0 || (*role != "supervisor" && *role != "helper" && *role != "recovery") || *launch == "" {
		return fmt.Errorf("private role and launch record required")
	}
	return vz.RunProcess(*role, *launch)
}
func main() {
	if e := run(os.Args[1:]); e != nil {
		fmt.Fprintln(os.Stderr, "apvmworker:", e)
		os.Exit(1)
	}
}
