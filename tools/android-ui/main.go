// android-ui drives the emulator by visible text, for tests/android/run.sh:
//
//	android-ui dump | tap <text> | wait <text> | text <text>
//
// A text ending in * matches by prefix; content descriptions match too.
package main

import (
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

var adb = func() string {
	if a := os.Getenv("ADB"); a != "" {
		return a
	}
	return filepath.Join(os.Getenv("HOME"), "Android/Sdk/platform-tools/adb")
}()

type node struct {
	text, desc string
	bounds     []int
}

func dump() string {
	_ = exec.Command(adb, "shell", "uiautomator", "dump", "/sdcard/ui.xml").Run()
	out, _ := exec.Command(adb, "shell", "cat", "/sdcard/ui.xml").Output()
	return string(out)
}

var (
	reNode   = regexp.MustCompile(`<node [^>]*>`)
	reText   = regexp.MustCompile(` text="([^"]*)"`)
	reDesc   = regexp.MustCompile(`content-desc="([^"]*)"`)
	reBounds = regexp.MustCompile(`bounds="([^"]*)"`)
	reNum    = regexp.MustCompile(`\d+`)
)

func nodes(xml string) []node {
	var out []node
	for _, n := range reNode.FindAllString(xml, -1) {
		t, d, b := reText.FindStringSubmatch(n), reDesc.FindStringSubmatch(n), reBounds.FindStringSubmatch(n)
		if t == nil || d == nil || b == nil {
			continue
		}
		var nums []int
		for _, s := range reNum.FindAllString(b[1], -1) {
			v, _ := strconv.Atoi(s)
			nums = append(nums, v)
		}
		if len(nums) == 4 {
			out = append(out, node{html.UnescapeString(t[1]), html.UnescapeString(d[1]), nums})
		}
	}
	return out
}

func find(text, xml string) *node {
	prefix, wild := text[:max(len(text)-1, 0)], len(text) > 0 && text[len(text)-1] == '*'
	for _, n := range nodes(xml) {
		if text == n.text || text == n.desc || wild && (hasPrefix(n.text, prefix) || hasPrefix(n.desc, prefix)) {
			return &n
		}
	}
	return nil
}

func hasPrefix(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }

func main() {
	if len(os.Args) < 2 || os.Args[1] != "dump" && len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: android-ui dump | tap <text> | wait <text> | text <text>")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "dump":
		for _, n := range nodes(dump()) {
			if s := n.text + n.desc; s != "" {
				label := n.text
				if label == "" {
					label = n.desc
				}
				fmt.Printf("%q %v\n", label, n.bounds)
			}
		}
	case "tap", "wait":
		for range 40 {
			if n := find(os.Args[2], dump()); n != nil {
				if os.Args[1] == "tap" {
					b := n.bounds
					_ = exec.Command(adb, "shell", "input", "tap", strconv.Itoa((b[0]+b[2])/2), strconv.Itoa((b[1]+b[3])/2)).Run()
				}
				fmt.Println("ok", n.text[:min(len(n.text), 300)])
				return
			}
			time.Sleep(time.Second)
		}
		fmt.Println("not found:", os.Args[2])
		os.Exit(1)
	case "text":
		if n := find(os.Args[2], dump()); n != nil {
			fmt.Println(n.text)
		} else {
			fmt.Println()
		}
	default:
		os.Exit(2)
	}
}
