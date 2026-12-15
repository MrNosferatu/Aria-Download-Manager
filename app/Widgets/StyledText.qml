import QtQuick
import qs.Common

// Stand-in for DMS's StyledText: the theme's text colour, font and size.
Text {
    color: Theme.surfaceText
    font.family: Theme.fontFamily
    font.pixelSize: Theme.fontSizeMedium
    renderType: Text.NativeRendering
    verticalAlignment: Text.AlignVCenter
}
