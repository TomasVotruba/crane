// Command crane is the CLI for the work on projects listed in projects.json.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/urfave/cli/v3"
)

func main() {
	app := &cli.Command{
		Name:  "crane",
		Usage: "lift popular PHP projects with Rector, one small pull-request at a time",
		Commands: []*cli.Command{
			reposCommand(),
			baselinesCommand(),
			discoverCommand(),
			exportCommand(),
			serveCommand(),
			rebasePrsCommand(),
			xdebugCommand(),
		},
	}

	if err := app.Run(context.Background(), os.Args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
