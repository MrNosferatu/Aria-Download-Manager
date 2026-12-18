//@ pragma UseQApplication
import QtQuick
import Quickshell
import Quickshell.Io
import qs.Services
import "./plugin"
import "./plugin/components"

// The standalone app: the DankBar widget's manager window, on any desktop.
// The widget's own QML runs unchanged; app/Common, app/Services, app/Widgets
// and app/Modules stand in for the DankMaterialShell parts it uses.
// Started by app/aria-download-manager-app (see there).
ShellRoot {
    id: shell

    //: At login the launcher starts it in the tray, the window closed.
    readonly property bool startHidden: Quickshell.env("ARIA_APP_HIDDEN") === "1"

    Component.onCompleted: {
        Aria2Service.standalone = true
        if (!startHidden)
            win.show()
    }

    Aria2Window {
        id: win

        service: Aria2Service
        // Closing the window leaves the tray icon; with no tray to come back
        // to it ends the app. Either way the manager keeps downloading.
        onVisibleChanged: {
            ToastService.windowShown = visible
            if (!visible && !(tray.item && tray.item.available) && !helper.ready)
                Qt.quit()
            helper.tellWindow()
        }

        Toasts {}
    }

    //: Loaded apart: its Qt.labs.platform module is a package of its own on
    //: some distributions. Without it the icon is the WebKitGTK window's.
    Loader {
        id: tray

        source: "Tray.qml"
        onStatusChanged: {
            if (status === Loader.Error)
                helper.running = true
        }
        onLoaded: {
            item.service = Aria2Service
            item.window = win
            item.quitRequested.connect(Qt.quit)
        }
    }

    //: The other tray icon (aria_tray.py), in a process of its own.
    Process {
        id: helper

        property bool ready: false

        function tellWindow() {
            if (ready)
                write(win.visible ? "visible\n" : "hidden\n")
        }

        command: ["python3", "-B", Quickshell.shellPath("aria_tray.py")]
        stdinEnabled: true
        stdout: SplitParser {
            onRead: line => {
                if (line === "ready") {
                    helper.ready = true
                    helper.tellWindow()
                } else if (line === "show") {
                    win.show()
                } else if (line === "hide") {
                    win.hide()
                } else if (line === "quit") {
                    Qt.quit()
                }
            }
        }
        onExited: code => {
            ready = false
            console.warn("no tray icon: neither Qt.labs.platform nor an AppIndicator library works here (" + code + ")")
            // Nothing left to bring the window back with.
            if (!win.visible)
                Qt.quit()
        }
    }

    //: `quickshell ipc -p <app> call aria open` from a second launch: one
    //: window, brought forward instead of a second copy. (Not "show": the
    //: quickshell CLI reads `call aria show` as its own `ipc show`.)
    IpcHandler {
        target: "aria"

        function open(): void {
            win.show()
        }

        function toggle(): void {
            win.toggle()
        }

        function quit(): void {
            Qt.quit()
        }

        //: Everything off: this app, the manager and aria2c (the tray's
        //: "Quit and stop downloads").
        function exit(): void {
            Aria2Service.exitAll()
        }
    }
}
