import QtQuick
import Quickshell.Io

// Stand-in for DMS's DankSocket: a Unix socket that keeps redialling. A
// Quickshell Socket cannot dial again after a failed attempt, so each attempt
// gets a fresh one, with a growing pause between attempts.
Item {
    id: root

    property string path: ""
    property var parser: null
    //: Whether a connection is wanted.
    property bool connected: false
    //: Whether there is one.
    property bool linkUp: false
    property int _attempt: 0

    signal connectionStateChanged

    onConnectedChanged: connected ? _dial() : _drop()
    onPathChanged: if (connected) _dial()

    function _dial() {
        _drop()
        holder.active = true
    }

    function _drop() {
        retry.stop()
        holder.active = false
        if (linkUp) {
            linkUp = false
            connectionStateChanged()
        }
    }

    function _later() {
        retry.interval = Math.min(400 * Math.pow(2, Math.min(_attempt, 6)), 15000)
        _attempt++
        retry.restart()
    }

    function send(data) {
        const socket = holder.item
        if (!socket)
            return
        let line = typeof data === "string" ? data : JSON.stringify(data)
        if (!line.endsWith("\n"))
            line += "\n"
        socket.write(line)
        socket.flush()
    }

    Loader {
        id: holder

        active: false
        // Dial once the item exists, so a connect that completes at once
        // finds it in place.
        onLoaded: item.connected = true

        sourceComponent: Socket {
            path: root.path
            parser: root.parser

            onConnectionStateChanged: {
                root.linkUp = connected
                root.connectionStateChanged()
                if (connected)
                    root._attempt = 0
                else if (root.connected)
                    root._later()
            }

            onError: {
                if (root.connected && !root.linkUp)
                    root._later()
            }
        }
    }

    Timer {
        id: retry

        onTriggered: if (root.connected && !root.linkUp) root._dial()
    }
}
