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

    //: --hidden (at login with the window off) keeps the process for the
    //: desktop notifications only; the launcher normally just opens it.
    readonly property bool startHidden: Quickshell.env("ARIA_APP_HIDDEN") === "1"

    Component.onCompleted: {
        Aria2Service.standalone = true
        if (!startHidden)
            win.show()
    }

    Aria2Window {
        id: win

        service: Aria2Service
        // Closing the window ends the app; the manager keeps downloading.
        onVisibleChanged: {
            ToastService.windowShown = visible
            if (!visible)
                Qt.quit()
        }

        Toasts {}
    }

    //: `quickshell ipc -p <app> call aria show` from a second launch: one
    //: window, brought forward instead of a second copy.
    IpcHandler {
        target: "aria"

        function show(): void {
            win.show()
        }

        function toggle(): void {
            win.toggle()
        }

        function quit(): void {
            Qt.quit()
        }
    }
}
