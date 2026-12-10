#!/usr/bin/env python3
"""ui.py dump | tap <text> [--desc] | wait <text> — drive the emulator by visible text."""
import re, subprocess, sys, time, os, html
ADB = os.path.expanduser("~/Android/Sdk/platform-tools/adb")
def dump():
    subprocess.run([ADB, "shell", "uiautomator", "dump", "/sdcard/ui.xml"], capture_output=True)
    return subprocess.run([ADB, "shell", "cat", "/sdcard/ui.xml"], capture_output=True, text=True).stdout
def nodes(xml):
    for m in re.finditer(r'<node [^>]*>', xml):
        n = m.group(0)
        t, d, b = (re.search(r' text="([^"]*)"', n), re.search(r'content-desc="([^"]*)"', n),
                   re.search(r'bounds="([^"]*)"', n))
        if not (t and d and b):
            continue
        t, d = t.group(1), d.group(1)
        b = list(map(int, re.findall(r'\d+', b.group(1))))
        yield html.unescape(t), html.unescape(d), b
def find(text, xml):
    for t, d, b in nodes(xml):
        if text in (t, d) or (text.endswith("*") and (t.startswith(text[:-1]) or d.startswith(text[:-1]))):
            return t, b
    return None
cmd = sys.argv[1]
if cmd == "dump":
    for t, d, b in nodes(dump()):
        if t or d: print(repr(t or d), b)
elif cmd in ("tap", "wait"):
    text = sys.argv[2]
    for _ in range(40):
        hit = find(text, dump())
        if hit:
            t, b = hit
            if cmd == "tap":
                subprocess.run([ADB, "shell", "input", "tap", str((b[0]+b[2])//2), str((b[1]+b[3])//2)])
            print("ok", t[:300]); sys.exit(0)
        time.sleep(1)
    print("not found:", text); sys.exit(1)
elif cmd == "text":
    hit = find(sys.argv[2], dump()); print(hit[0] if hit else "")
