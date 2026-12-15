pragma Singleton

import QtQuick
import Quickshell

// Stand-in for DMS's ToastService: the app window shows these (Toasts.qml);
// with no window open, the desktop's notifications do.
Singleton {
    id: root

    property var toasts: []
    property int _next: 0
    property bool windowShown: false

    function _push(level, title, body) {
        const t = {
            "id": ++_next,
            "level": level,
            "title": String(title || ""),
            "body": String(body || "")
        }
        toasts = toasts.concat([t]).slice(-4)
        if (!windowShown)
            Quickshell.execDetached(["notify-send", "-a", "Aria Download Manager",
                                     "-u", level === "error" ? "critical" : "normal", t.title, t.body])
        return t.id
    }

    function dismiss(id) {
        toasts = toasts.filter(t => t.id !== id)
    }

    function showInfo(title, body) {
        return _push("info", title, body)
    }

    function showWarning(title, body) {
        return _push("warn", title, body)
    }

    function showError(title, body) {
        return _push("error", title, body)
    }
}
