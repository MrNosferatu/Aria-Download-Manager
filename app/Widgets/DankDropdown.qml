import QtQuick
import QtQuick.Controls
import qs.Common

// Stand-in for DMS's DankDropdown: pick one of `options` (strings);
// valueChanged(value) when the user does.
Item {
    id: root

    property var options: []
    property string currentValue: ""
    property bool compactMode: false
    property string text: ""

    signal valueChanged(string value)

    implicitHeight: 40

    Rectangle {
        anchors.fill: parent
        radius: Theme.cornerRadius / 1.5
        color: Theme.surfaceContainerHigh
        border.width: 1
        border.color: area.containsMouse ? Theme.outline : Theme.outlineVariant

        StyledText {
            anchors.left: parent.left
            anchors.right: arrow.left
            anchors.leftMargin: 12
            anchors.verticalCenter: parent.verticalCenter
            text: root.currentValue
            elide: Text.ElideRight
        }

        DankIcon {
            id: arrow

            anchors.right: parent.right
            anchors.rightMargin: 8
            anchors.verticalCenter: parent.verticalCenter
            name: "expand_more"
            size: 20
            color: Theme.surfaceVariantText
        }

        MouseArea {
            id: area

            anchors.fill: parent
            hoverEnabled: true
            cursorShape: Qt.PointingHandCursor
            onClicked: menu.open()
        }
    }

    Popup {
        id: menu

        y: root.height + 4
        width: root.width
        padding: 4
        background: Rectangle {
            radius: Theme.cornerRadius / 1.5
            color: Theme.surfaceContainerHighest
            border.width: 1
            border.color: Theme.outlineVariant
        }

        contentItem: Column {
            Repeater {
                model: root.options

                Rectangle {
                    id: item

                    required property var modelData

                    width: menu.width - 8
                    height: 34
                    radius: 6
                    color: itemArea.containsMouse ? Theme.withAlpha(Theme.surfaceText, 0.08) : "transparent"

                    StyledText {
                        anchors.left: parent.left
                        anchors.leftMargin: 10
                        anchors.verticalCenter: parent.verticalCenter
                        text: String(item.modelData)
                        color: String(item.modelData) === root.currentValue ? Theme.primary : Theme.surfaceText
                    }

                    MouseArea {
                        id: itemArea

                        anchors.fill: parent
                        hoverEnabled: true
                        onClicked: {
                            menu.close()
                            root.valueChanged(String(item.modelData))
                        }
                    }
                }
            }
        }
    }
}
