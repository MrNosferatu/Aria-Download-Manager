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
            if (!visible && !tray.available)
                Qt.quit()
        }

        Toasts {}
    }

    Tray {
        id: tray

        service: Aria2Service
        window: win
        onQuitRequested: Qt.quit()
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
