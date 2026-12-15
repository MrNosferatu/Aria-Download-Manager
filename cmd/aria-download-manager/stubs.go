package main

import (
	"fmt"
	"os"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
)

// Filled in as the native host, opener and appstart are ported.

func nativeHost(args []string) int {
	fmt.Fprintln(os.Stderr, "native-host: not ported yet")
	return 1
}

func installNativeHost(cfg *config.Config, ids []string) int {
	fmt.Fprintln(os.Stderr, "--install-native-host: not ported yet")
	return 1
}

func installDesktopEntry(cfg *config.Config) int {
	fmt.Fprintln(os.Stderr, "--install-desktop-entry: not ported yet")
	return 1
}

func appEntries(uninstall, autostart bool) int {
	fmt.Fprintln(os.Stderr, "--install-app: not ported yet")
	return 1
}
