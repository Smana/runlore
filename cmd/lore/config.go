// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/Smana/runlore/internal/app"
)

const configUsage = "usage: lore config check --config <file>"

// runConfig is the `lore config` subcommand. It returns the exit status: 0 when
// `lore serve` would start with the file, 1 when it would not, 2 on wrong usage.
func runConfig(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("config check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "", "config file to check")
	if len(args) == 0 || args[0] != "check" || fs.Parse(args[1:]) != nil || *path == "" || fs.NArg() > 0 {
		_, _ = fmt.Fprintln(stderr, configUsage)
		return 2
	}
	if err := app.CheckConfig(*path, stdout); err != nil {
		_, _ = fmt.Fprintln(stderr, "config check:", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "%s: RunLore would start with this config\n", *path)
	return 0
}
