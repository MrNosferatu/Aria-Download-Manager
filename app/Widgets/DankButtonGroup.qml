import QtQuick
import qs.Common

// Stand-in for DMS's DankButtonGroup: one choice out of a row of segments.
// selectionChanged(index, selected) as DMS sends it.
Row {
    id: group

    property var model: []
    property int currentIndex: 0
    property string size: "medium"
    readonly property real segmentHeight: size === "small" ? 30 : 36

    signal selectionChanged(int index, bool selected)

    spacing: 0

    Repeater {
        model: group.model

        Rectangle {
            id: seg

            required property int index
            required property var modelData
            readonly property bool on: index === group.currentIndex

            width: label.implicitWidth + 24
            height: group.segmentHeight
            radius: 0
            color: on ? Theme.secondaryContainer : (area.containsMouse ? Theme.withAlpha(Theme.surfaceText, 0.06) : "transparent")
            border.width: 1
            border.color: Theme.outlineVariant

            StyledText {
                id: label

                anchors.centerIn: parent
                text: String(seg.modelData)
                font.pixelSize: Theme.fontSizeSmall + 1
                font.weight: seg.on ? Font.Medium : Font.Normal
                color: seg.on ? Theme.onSecondaryContainer : Theme.surfaceText
            }

            MouseArea {
                id: area

                anchors.fill: parent
                hoverEnabled: true
                cursorShape: Qt.PointingHandCursor
                onClicked: {
                    group.currentIndex = seg.index
                    group.selectionChanged(seg.index, true)
                }
            }
        }
    }
}
