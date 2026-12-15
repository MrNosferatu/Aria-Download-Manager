import QtQuick
import QtQuick.Controls
import qs.Common

// Stand-in for DMS's DankActionButton: an icon button with a hover layer and
// a tooltip.
Rectangle {
    id: button

    property string iconName: ""
    property real iconSize: 20
    property color iconColor: Theme.surfaceText
    property real buttonSize: 32
    property string tooltipText: ""
    property color backgroundColor: "transparent"
    property bool circular: true

    signal clicked

    width: buttonSize
    height: buttonSize
    radius: circular ? buttonSize / 2 : Theme.cornerRadius / 1.5
    color: area.containsMouse && enabled ? Qt.tint(backgroundColor, Theme.withAlpha(iconColor, area.pressed ? 0.16 : 0.08))
                                         : backgroundColor

    DankIcon {
        anchors.centerIn: parent
        name: button.iconName
        size: button.iconSize
        color: button.iconColor
    }

    MouseArea {
        id: area

        anchors.fill: parent
        hoverEnabled: true
        cursorShape: button.enabled ? Qt.PointingHandCursor : Qt.ArrowCursor
        enabled: button.enabled
        onClicked: button.clicked()
    }

    ToolTip.visible: tooltipText !== "" && area.containsMouse
    ToolTip.delay: 600
    ToolTip.text: tooltipText
}
