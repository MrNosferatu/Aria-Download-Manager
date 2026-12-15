import QtQuick

// Stand-in for DMS's PopoutComponent: the bar popout's content column. In the
// app it only ever sits inside the window, which has its own title bar.
Column {
    property string headerText: ""
    property string detailsText: ""
    property bool showCloseButton: false
    property var closePopout: null
    property var parentPopout: null

    spacing: 0
}
