import QtQuick
import Qt.labs.platform as Platform
import "./plugin/lib/Fmt.js" as Fmt

// The app's icon in the system tray (StatusNotifierItem): what the DankBar
// widget is on DankMaterialShell, for every other desktop. KDE, Xfce,
// Cinnamon, MATE, LXQt and Waybar show it; GNOME needs the AppIndicator
// extension. Without a tray `available` is false and the app quits with its
// window, as before.
Platform.SystemTrayIcon {
    id: tray

    required property var service
    required property var window

    signal quitRequested

    readonly property bool downloading: service.connected && service.downloadSpeed > 0
    readonly property string state: !service.connected ? "Manager offline"
                                    : service.sessionPaused ? "Transfers halted"
                                    : service.activeCount > 0 ? service.activeCount + " active"
                                    : "Idle"

    function toggleWindow() {
        if (window.visible)
            window.hide()
        else
            window.show()
    }

    // Shown only once the icon is set: Qt refuses a tray icon without one.
    visible: false
    Component.onCompleted: visible = true

    icon.source: Qt.resolvedUrl(downloading ? "icons/tray-active.svg"
                                : service.unseenFinished > 0 ? "icons/tray-done.svg"
                                : "icons/tray.svg")
    tooltip: "Aria Download Manager · " + state
             + (service.connected ? " · ↓ " + Fmt.speed(service.downloadSpeed) + "  ↑ " + Fmt.speed(service.uploadSpeed) : "")
             + (service.unseenFinished > 0 ? " · " + service.unseenFinished + " finished" : "")
             + (service.slowMode ? " · slow mode" : "")

    onActivated: reason => {
        if (reason === Platform.SystemTrayIcon.Trigger || reason === Platform.SystemTrayIcon.DoubleClick)
            toggleWindow()
        else if (reason === Platform.SystemTrayIcon.MiddleClick && service.connected)
            service.toggleSession()
    }

    menu: Platform.Menu {
        Platform.MenuItem {
            text: tray.window.visible ? "Hide the window" : "Open Aria Download Manager"
            onTriggered: tray.toggleWindow()
        }

        Platform.MenuSeparator {}

        Platform.MenuItem {
            text: tray.service.sessionPaused ? "Resume transfers" : "Halt transfers"
            enabled: tray.service.connected
            onTriggered: tray.service.toggleSession()
        }

        Platform.MenuItem {
            id: slowItem

            text: "Slow mode (" + tray.service.slowLimitText + ")"
            enabled: tray.service.connected
            checkable: true
            checked: tray.service.slowMode
            onTriggered: {
                tray.service.setSlowMode(checked)
                // The click flipped it; the manager's answer decides.
                checked = Qt.binding(() => tray.service.slowMode)
            }
        }

        Platform.MenuSeparator {}

        Platform.MenuItem {
            text: "Close the app (downloads keep going)"
            onTriggered: tray.quitRequested()
        }

        //: Everything off: this app, the manager and aria2c, until the next
        //: login or launch. Downloads pick up where they were then.
        Platform.MenuItem {
            text: "Quit and stop downloads"
            onTriggered: tray.service.exitAll()
        }
    }
}
