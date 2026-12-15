// Command aria-download-manager is the manager: the background server for the
// browser extension and the widget, and its install helpers.
package main

import (
	"os"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/cli"
)

func main() { os.Exit(cli.Run(os.Args[1:])) }
