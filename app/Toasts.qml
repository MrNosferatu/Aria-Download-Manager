import QtQuick
import qs.Common
import qs.Services
import qs.Widgets

// The app's toasts, bottom right of the window (DMS draws its own).
Column {
    anchors.right: parent.right
    anchors.bottom: parent.bottom
    anchors.margins: Theme.spacingL
    spacing: Theme.spacingS
    z: 1000
    width: 360

    Repeater {
        model: ToastService.toasts

        Rectangle {
            id: toast

            required property var modelData
            readonly property color accent: modelData.level === "error" ? Theme.error
                                            : modelData.level === "warn" ? Theme.warning : Theme.primary

            width: parent.width
            height: body.implicitHeight + 20
            radius: Theme.cornerRadius
            color: Theme.surfaceContainerHighest
            border.width: 1
            border.color: Theme.withAlpha(accent, 0.6)

            Timer {
                running: true
                interval: toast.modelData.level === "error" ? 8000 : 4000
                onTriggered: ToastService.dismiss(toast.modelData.id)
            }

            Column {
                id: body

                anchors.left: parent.left
                anchors.right: parent.right
                anchors.verticalCenter: parent.verticalCenter
                anchors.leftMargin: 14
                anchors.rightMargin: 14
                spacing: 2

                StyledText {
                    width: parent.width
                    text: toast.modelData.title
                    font.weight: Font.Medium
                    color: toast.accent
                    wrapMode: Text.Wrap
                }

                StyledText {
                    width: parent.width
                    visible: text !== ""
                    text: toast.modelData.body
                    font.pixelSize: Theme.fontSizeSmall
                    color: Theme.surfaceVariantText
                    wrapMode: Text.Wrap
                    maximumLineCount: 4
                    elide: Text.ElideRight
                }
            }

            MouseArea {
                anchors.fill: parent
                onClicked: ToastService.dismiss(toast.modelData.id)
            }
        }
    }
}
