pragma Singleton

import QtQuick
import Quickshell
import Quickshell.Io

// Stand-in for DMS's SettingsData: only the plugin's own settings, which the
// widget reads as SettingsData.pluginSettings.ariaDownloadManager. Kept in
// ~/.config/aria-download-manager/app.json (DMS keeps its own copy for the bar).
Singleton {
    id: root

    readonly property string file: (Quickshell.env("XDG_CONFIG_HOME") || (Quickshell.env("HOME") + "/.config"))
                                   + "/aria-download-manager/app.json"
    property var pluginSettings: ({
            "ariaDownloadManager": {}
        })

    function set(pluginId, key, value) {
        const all = Object.assign({}, pluginSettings)
        const mine = Object.assign({}, all[pluginId] || {})
        mine[key] = value
        all[pluginId] = mine
        pluginSettings = all
        store.setText(JSON.stringify(mine, null, 2) + "\n")
    }

    FileView {
        id: store

        path: root.file
        blockLoading: true
        atomicWrites: true
        printErrors: false
        onLoaded: {
            try {
                const data = JSON.parse(text() || "{}")
                root.pluginSettings = {
                    "ariaDownloadManager": data && typeof data === "object" ? data : {}
                }
            } catch (e) {
                console.warn("app.json is not valid JSON, using defaults:", e)
            }
        }
    }

    Process {
        // FileView will not create a missing folder.
        running: true
        command: ["mkdir", "-p", root.file.replace(/\/[^/]*$/, "")]
    }
}
