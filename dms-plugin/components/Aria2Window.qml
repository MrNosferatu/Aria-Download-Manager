import QtQuick
import Quickshell
import qs.Common
import qs.Services
import qs.Widgets

//: The manager as a normal, movable, resizable window. Same content as the bar
//: popout — it hosts the very same Aria2Popout — but it survives a click
//: elsewhere, which the layer-shell popout cannot.
DankFloatingWindow {
    id: win

    property var service: null

    signal dockRequested

    readonly property int titleBarHeight: 44
    readonly property int margin: Theme.spacingM
    //: Wide enough for a rail, the list and a detail pane side by side;
    //: narrower, the window shows the popout's layout.
    readonly property bool wideLayout: body.width >= 900

    //: Settings → Window: open floating at the chosen size, or tiled, placed
    //: by niri, Hyprland or sway like any other window.
    readonly property var cfg: service ? service.cfg : ({})
    readonly property bool floating: cfg.windowMode !== "tiled"
    //: Tiled, the width its column opens at: "default" (niri's own), "half",
    //: "two-thirds" or "full".
    readonly property string columnWidth: cfg.windowColumn || "default"

    //: niri opens a window of fixed size (minimum = maximum) floating, as it
    //: does a dialog; any other opens tiled and only then gets floated, a
    //: visible jump. So a floating window maps fixed at its size and becomes
    //: resizable a moment later.
    property bool settling: false

    Timer {
        id: settleTimer

        interval: 400
        onTriggered: win.settling = false
    }

    function show() {
        if (visible) {
            bringForward(null)
            return
        }
        settling = floating
        visible = true
        if (settling)
            settleTimer.restart()
    }

    function hide() {
        visible = false
    }

    //: Open but out of sight, on another workspace or monitor, the window is
    //: brought forward (the compositor switches there) instead of closed
    //: unseen. `onFocused(wasFocused)` hears whether it already had the focus;
    //: where no compositor answers, it counts as focused.
    function bringForward(onFocused) {
        if (!service || !service.connected) {
            if (onFocused)
                onFocused(true)
            return
        }
        service.request("POST", "/api/window/focus", {
                            "title": win.title,
                            "exact": true
                        }, (data, error) => {
                            const focused = !!error || !data || !data.by || !data.found || !!data.wasFocused
                            if (onFocused)
                                onFocused(focused)
                        })
    }

    function toggle() {
        if (!visible) {
            show()
            return
        }
        bringForward(wasFocused => {
                         if (wasFocused)
                             win.hide()
                     })
    }

    //: Fills the screen, or puts the window back. niri ignores a floating
    //: window's own maximize request, so the manager asks the compositor; the
    //: plain request is the fallback where it cannot.
    property bool filled: false

    function toggleMaximize() {
        if (!service || !service.connected) {
            windowControls.tryToggleMaximize()
            return
        }
        service.request("POST", "/api/window/maximize", {
                            "title": win.title,
                            "exact": true
                        }, (data, error) => {
                            if (error || !data || !data.by) {
                                windowControls.tryToggleMaximize()
                                return
                            }
                            if (data.maximized !== null && data.maximized !== undefined)
                                win.filled = data.maximized
                            else
                                win.filled = !win.filled
                        })
    }

    title: "Aria Download Manager"
    minimumSize: settling ? Qt.size(implicitWidth, implicitHeight) : Qt.size(520, 420)
    // Qt's own "no limit" (QWINDOWSIZE_MAX): a 0 × 0 maximum would be ignored
    // and leave the window stuck at the size it opened with.
    maximumSize: settling ? Qt.size(implicitWidth, implicitHeight) : Qt.size(16777215, 16777215)
    //: The chosen size, kept inside a smaller screen (room left for bars).
    readonly property int screenWidth: screen && screen.width > 0 ? screen.width - 48 : 16777215
    readonly property int screenHeight: screen && screen.height > 0 ? screen.height - 80 : 16777215
    implicitWidth: Math.max(520, Math.min(parseInt(cfg.windowWidth) || 1120, screenWidth))
    implicitHeight: Math.max(420, Math.min(parseInt(cfg.windowHeight) || 820, screenHeight))
    visible: false

    onClosed: win.visible = false
    //: On niri / Hyprland / sway a new window tiles; set to open floating, the
    //: manager asks the compositor to float this one (desktop.float_windows),
    //: so no window rule is needed.
    onVisibleChanged: {
        // A reopened window comes back at its normal size.
        if (!visible)
            filled = false
        if (visible && service && !floating && columnWidth !== "default")
            service.request("POST", "/api/window/column", {
                                "title": win.title,
                                "exact": true,
                                "width": win.columnWidth
                            }, (data, error) => {
                                // Hyprland has no columns: full maximizes it.
                                if (!error && data && data.maximized)
                                    win.filled = true
                            })
        if (visible && service && floating)
            service.request("POST", "/api/window/float", {
                                "title": win.title,
                                "exact": true,
                                "width": win.implicitWidth,
                                "height": win.implicitHeight
                            })
    }

    Item {
        anchors.fill: parent

        Item {
            id: titleBar

            anchors.top: parent.top
            anchors.left: parent.left
            anchors.right: parent.right
            height: win.titleBarHeight
            z: 10

            //: The move starts once the pointer drags: started on the press,
            //: the window manager takes the pointer (X11, sway) and the second
            //: click of a double-click never arrives.
            MouseArea {
                property point pressAt
                property bool moving: false

                anchors.fill: parent
                onPressed: mouse => {
                               pressAt = Qt.point(mouse.x, mouse.y)
                               moving = false
                           }
                onPositionChanged: mouse => {
                                       if (pressed && !moving && Math.abs(mouse.x - pressAt.x) + Math.abs(mouse.y - pressAt.y) > 4) {
                                           moving = true
                                           windowControls.tryStartMove()
                                       }
                                   }
                onReleased: moving = false
                onCanceled: moving = false
                onDoubleClicked: win.toggleMaximize()
            }

            Row {
                anchors.left: parent.left
                anchors.leftMargin: Theme.spacingM
                anchors.verticalCenter: parent.verticalCenter
                spacing: Theme.spacingS

                DankIcon {
                    anchors.verticalCenter: parent.verticalCenter
                    name: "download"
                    size: Theme.iconSize - 2
                    color: Theme.primary
                }

                StyledText {
                    anchors.verticalCenter: parent.verticalCenter
                    text: "Aria Download Manager"
                    font.pixelSize: Theme.fontSizeLarge
                    font.weight: Font.Medium
                    color: Theme.surfaceText
                }
            }

            Row {
                anchors.right: parent.right
                anchors.rightMargin: Theme.spacingS
                anchors.verticalCenter: parent.verticalCenter
                spacing: Theme.spacingXS

                ManagerActions {
                    anchors.verticalCenter: parent.verticalCenter
                    service: win.service
                    inWindow: true
                    onDockRequested: {
                        win.hide()
                        win.dockRequested()
                    }
                }

                DankActionButton {
                    anchors.verticalCenter: parent.verticalCenter
                    visible: windowControls.canMaximize
                    circular: false
                    iconName: win.filled || win.maximized ? "fullscreen_exit" : "fullscreen"
                    iconSize: Theme.iconSize - 4
                    iconColor: Theme.surfaceText
                    tooltipText: win.filled || win.maximized ? "Restore size" : "Fill the screen"
                    onClicked: win.toggleMaximize()
                }

                DankActionButton {
                    anchors.verticalCenter: parent.verticalCenter
                    circular: false
                    iconName: "close"
                    iconSize: Theme.iconSize - 4
                    iconColor: Theme.surfaceText
                    onClicked: win.hide()
                }
            }
        }

        Item {
            id: body

            anchors.top: titleBar.bottom
            anchors.left: parent.left
            anchors.right: parent.right
            anchors.bottom: parent.bottom
            anchors.leftMargin: win.margin
            anchors.rightMargin: win.margin
            anchors.bottomMargin: win.margin

            //: Only while the window is shown: a hidden window kept its whole
            //: tree running (about 6% CPU and 80 MB for as long as DMS ran).
            Loader {
                anchors.fill: parent
                active: win.visible && win.wideLayout

                sourceComponent: WideManager {
                    service: win.service
                    hostVisible: win.visible
                }
            }

            Loader {
                width: body.width
                active: win.visible && !win.wideLayout

                sourceComponent: Aria2Popout {
                    width: body.width
                    service: win.service
                    inWindow: true
                    hostVisible: win.visible && !win.wideLayout
                    // The window owns its height, so the tab area takes whatever is
                    // left once the header, stats and tab bar have had their share.
                    contentHeight: Math.max(200, body.height - chromeHeight)
                }
            }
        }
    }

    FloatingWindowControls {
        id: windowControls

        targetWindow: win
    }
}
