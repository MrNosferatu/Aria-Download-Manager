import QtQuick
import qs.Common

// Stand-in for DMS's DankButton: a filled text button.
Rectangle {
    id: button

    property string text: ""
    property string iconName: ""
    property real buttonHeight: 40
    property color backgroundColor: Theme.primary
    property color textColor: Theme.onPrimary

    signal clicked

    implicitWidth: row.implicitWidth + 32
    implicitHeight: buttonHeight
    height: buttonHeight
    radius: buttonHeight / 2
    color: area.containsMouse ? Qt.tint(backgroundColor, Theme.withAlpha(textColor, 0.08)) : backgroundColor
    opacity: enabled ? 1 : 0.5

    Row {
        id: row

        anchors.centerIn: parent
        spacing: 6

        DankIcon {
            anchors.verticalCenter: parent.verticalCenter
            visible: button.iconName !== ""
            name: button.iconName
            size: 18
            color: button.textColor
        }

        StyledText {
            anchors.verticalCenter: parent.verticalCenter
            text: button.text
            color: button.textColor
            font.weight: Font.Medium
        }
    }

    MouseArea {
        id: area

        anchors.fill: parent
        hoverEnabled: true
        cursorShape: Qt.PointingHandCursor
        onClicked: button.clicked()
    }
}
