import QtQuick
import qs.Common

// Stand-in for DMS's FloatingWindowControls: the window draws its own title
// bar everywhere, so it is frameless, moved by that bar and resized by its
// edges, the same on GNOME, KDE, wlroots and X11.
Item {
    id: root

    required property var targetWindow
    readonly property real edge: 6
    readonly property bool canMaximize: targetWindow.minimumSize.width !== targetWindow.maximumSize.width
                                        || targetWindow.minimumSize.height !== targetWindow.maximumSize.height
    readonly property var backing: Window.window

    anchors.fill: parent
    z: 100

    onBackingChanged: {
        if (backing)
            backing.flags = backing.flags | Qt.FramelessWindowHint
    }

    function tryStartMove() {
        if (backing && typeof backing.startSystemMove === "function")
            backing.startSystemMove()
    }

    function tryStartResize(edges) {
        if (canMaximize && backing && typeof backing.startSystemResize === "function")
            backing.startSystemResize(edges)
    }

    function tryToggleMaximize() {
        if (canMaximize)
            targetWindow.maximized = !targetWindow.maximized
    }

    component Grip: MouseArea {
        property int edges: 0

        visible: root.canMaximize && !root.targetWindow.maximized
        hoverEnabled: true
        onPressed: root.tryStartResize(edges)
    }

    Grip { anchors { left: parent.left; right: parent.right; top: parent.top; leftMargin: root.edge; rightMargin: root.edge } height: root.edge; edges: Qt.TopEdge; cursorShape: Qt.SizeVerCursor }
    Grip { anchors { left: parent.left; right: parent.right; bottom: parent.bottom; leftMargin: root.edge; rightMargin: root.edge } height: root.edge; edges: Qt.BottomEdge; cursorShape: Qt.SizeVerCursor }
    Grip { anchors { left: parent.left; top: parent.top; bottom: parent.bottom; topMargin: root.edge; bottomMargin: root.edge } width: root.edge; edges: Qt.LeftEdge; cursorShape: Qt.SizeHorCursor }
    Grip { anchors { right: parent.right; top: parent.top; bottom: parent.bottom; topMargin: root.edge; bottomMargin: root.edge } width: root.edge; edges: Qt.RightEdge; cursorShape: Qt.SizeHorCursor }
    Grip { anchors { left: parent.left; top: parent.top } width: root.edge * 2; height: root.edge * 2; edges: Qt.LeftEdge | Qt.TopEdge; cursorShape: Qt.SizeFDiagCursor }
    Grip { anchors { right: parent.right; bottom: parent.bottom } width: root.edge * 2; height: root.edge * 2; edges: Qt.RightEdge | Qt.BottomEdge; cursorShape: Qt.SizeFDiagCursor }
    Grip { anchors { right: parent.right; top: parent.top } width: root.edge * 2; height: root.edge * 2; edges: Qt.RightEdge | Qt.TopEdge; cursorShape: Qt.SizeBDiagCursor }
    Grip { anchors { left: parent.left; bottom: parent.bottom } width: root.edge * 2; height: root.edge * 2; edges: Qt.LeftEdge | Qt.BottomEdge; cursorShape: Qt.SizeBDiagCursor }
}
