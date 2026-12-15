import QtQuick
import qs.Common

// Stand-in for DMS's DankIcon: a Material Symbols glyph by name (ligature).
// Without the font a name would print as a word, so it stays blank instead.
Text {
    id: icon

    property string name: ""
    property real size: Theme.iconSize
    property bool filled: false

    width: size
    height: size
    text: Theme.iconFontReady ? name : ""
    color: Theme.surfaceText
    font.family: Theme.iconFontFamily
    font.pixelSize: size
    font.variableAxes: ({
            "FILL": icon.filled ? 1 : 0
        })
    horizontalAlignment: Text.AlignHCenter
    verticalAlignment: Text.AlignVCenter
    renderType: Text.NativeRendering
}
