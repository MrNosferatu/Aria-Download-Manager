package cli

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/appstart"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/ipc"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/nativehost"
	"github.com/MrNosferatu/Aria-Download-Manager/internal/opener"
)

func envSocket() string {
	if v := os.Getenv(nativehost.SocketEnv); v != "" {
		return v
	}
	return ipc.DefaultSocketPath()
}

func nativeHost(args []string) int {
	return nativehost.NewRelay(envSocket(), os.Stdin, os.Stdout).Run()
}

func openArgs(args []string) int { return opener.Main(args, envSocket()) }

// shutdown asks the running manager to stop and waits until it has (its
// socket gone), up to 30 s. Exit 0 also when none was running.
func shutdown() int {
	sock := envSocket()
	conn, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		return 0
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = conn.Write([]byte(`{"id":1,"method":"POST","path":"/api/shutdown"}` + "\n"))
	_, _ = bufio.NewReader(conn).ReadBytes('\n')
	_ = conn.Close()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if c, err := net.DialTimeout("unix", sock, time.Second); err != nil {
			return 0
		} else {
			_ = c.Close()
		}
	}
	fmt.Fprintln(os.Stderr, "the manager did not stop within 30 s")
	return 1
}

// ping: exit 0 when the manager's socket accepts a connection (the app's
// launcher asks before it starts one).
func ping() int {
	conn, err := net.DialTimeout("unix", envSocket(), time.Second)
	if err != nil {
		return 1
	}
	_ = conn.Close()
	return 0
}

func executable() string {
	exe, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		return real
	}
	return exe
}

func installNativeHost(cfg *config.Config, ids []string) int {
	socketPath := ipc.SocketPathFor(cfg)
	lines, err := nativehost.Install(socketPath, filepath.Join(projectDir(), "extension"), ids, stateDir(), executable())
	for _, l := range lines {
		fmt.Println(l)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	fmt.Printf("socket     %s\n", socketPath)
	fmt.Println("Restart the browser (or reload the extension) to pick it up.")
	return 0
}

func installDesktopEntry(cfg *config.Config) int {
	lines, err := opener.Install(ipc.SocketPathFor(cfg), stateDir(), executable())
	for _, l := range lines {
		fmt.Println(l)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	fmt.Println("Make it the default with:")
	fmt.Printf("  xdg-mime default %s %s\n", opener.DesktopID, strings.Join(opener.MIMETypes, " "))
	return 0
}

func appEntries(uninstall, autostart bool) int {
	if uninstall {
		appstart.Uninstall()
		fmt.Println("removed    the window's menu and login entries")
		return 0
	}
	lines, err := appstart.Install(&autostart)
	for _, l := range lines {
		fmt.Println(l)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	return 0
}
