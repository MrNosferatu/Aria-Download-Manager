import QtQuick
import QtQuick.Controls

// Stand-in for DMS's DankListView: a ListView with a scroll bar.
ListView {
    property bool fadeEdges: true

    boundsBehavior: Flickable.StopAtBounds
    ScrollBar.vertical: ScrollBar {
        policy: ScrollBar.AsNeeded
    }
}
