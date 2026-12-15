import QtQuick
import QtQuick.Controls

// Stand-in for DMS's DankFlickable: a Flickable with a scroll bar.
// fadeEdges is the widget's own (its layer.effect does the fading).
Flickable {
    property bool fadeEdges: true

    boundsBehavior: Flickable.StopAtBounds
    ScrollBar.vertical: ScrollBar {
        policy: ScrollBar.AsNeeded
    }
}
