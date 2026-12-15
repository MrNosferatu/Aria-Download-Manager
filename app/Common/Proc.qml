pragma Singleton

import QtQuick
import Quickshell
import Quickshell.Io

// Stand-in for DMS's Proc.runCommand(id, argv, callback(stdout, exitCode), delayMs):
// one process per id, a newer call replacing one still running.
Singleton {
    id: root

    property var running: ({})

    function runCommand(id, command, callback, delayMs) {
        const old = running[id]
        if (old) {
            old.callback = null
            old.running = false
            old.destroy()
        }
        const proc = runner.createObject(root, {
                                             "command": command,
                                             "callback": callback || null,
                                             "key": id
                                         })
        running[id] = proc
        if (delayMs > 0)
            Qt.callLater(() => proc.running = true)
        else
            proc.running = true
    }

    Component {
        id: runner

        Process {
            id: proc

            property var callback: null
            property string key: ""

            stdout: StdioCollector {
                id: out
            }

            onExited: exitCode => {
                if (root.running[proc.key] === proc)
                    delete root.running[proc.key]
                const cb = proc.callback
                proc.callback = null
                if (cb)
                    cb(out.text, exitCode)
                proc.destroy()
            }
        }
    }
}
