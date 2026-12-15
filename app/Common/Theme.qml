pragma Singleton

import QtQuick
import Quickshell

// Stand-in for DankMaterialShell's Theme, so the widget's QML runs as a
// standalone app on any desktop. Same names, values close to DMS's defaults;
// the colours are the browser extension's (extension/lib/design.css), so the
// app, the extension and the bar widget read as one product.
Singleton {
    id: theme

    //: "auto" follows the desktop's light/dark setting where Qt can read it.
    readonly property string mode: (SettingsData.pluginSettings.ariaDownloadManager || {}).appTheme || "auto"
    readonly property bool isLight: mode === "light"
                                    || (mode === "auto" && Qt.styleHints.colorScheme === Qt.ColorScheme.Light)

    function pick(light, dark) {
        return isLight ? light : dark
    }

    function withAlpha(c, a) {
        return Qt.rgba(c.r, c.g, c.b, a)
    }

    readonly property color surface: pick("#f8fafd", "#0a0d12")
    readonly property color surfaceContainerLowest: pick("#ffffff", "#07090d")
    readonly property color surfaceContainerLow: pick("#f1f3f7", "#101318")
    readonly property color surfaceContainer: pick("#eaedf1", "#15181e")
    readonly property color surfaceContainerHigh: pick("#e2e5e9", "#1c1f25")
    readonly property color surfaceContainerHighest: pick("#d9dce2", "#24282e")
    readonly property color surfaceText: pick("#171b22", "#e5e8ed")
    readonly property color surfaceVariantText: pick("#4d535d", "#a0a5ae")
    readonly property color outline: pick("#7b818a", "#646971")
    readonly property color outlineVariant: pick("#caced4", "#2d3137")

    readonly property color primary: pick("#0060c1", "#88c1ff")
    readonly property color onPrimary: pick("#fcfcfc", "#001d48")
    readonly property color primaryContainer: pick("#cce4ff", "#083c75")
    readonly property color onPrimaryContainer: pick("#002252", "#cfe7ff")
    readonly property color primarySelected: withAlpha(primary, 0.3)
    readonly property color secondaryContainer: pick("#d5dfeb", "#242f3d")
    readonly property color onSecondaryContainer: pick("#15202d", "#d5dfeb")
    readonly property color tertiary: pick("#724aab", "#c8aefa")
    readonly property color error: pick("#c21725", "#fd8a8c")
    readonly property color onError: pick("#ffffff", "#410006")
    readonly property color errorContainer: pick("#ffd8d4", "#58131a")
    readonly property color success: pick("#008140", "#63d18f")
    readonly property color warning: pick("#b37000", "#f9b64f")

    readonly property color inverseSurface: pick("#2b2f36", "#e5e8ed")
    readonly property color inverseOnSurface: pick("#eef1f5", "#171b22")
    readonly property color inversePrimary: pick("#88c1ff", "#0060c1")

    readonly property string fontFamily: Qt.application.font.family
    readonly property real fontSizeSmall: 12
    readonly property real fontSizeMedium: 14
    readonly property real fontSizeLarge: 16

    readonly property real spacingXS: 4
    readonly property real spacingS: 8
    readonly property real spacingM: 12
    readonly property real spacingL: 16
    readonly property real spacingXL: 24
    readonly property real cornerRadius: 12
    readonly property real iconSize: 24
    readonly property real iconSizeSmall: 16

    readonly property int shortDuration: 150
    readonly property int mediumDuration: 250
    readonly property int currentAnimationBaseDuration: 250
    readonly property int standardEasing: Easing.OutCubic

    // ---- the icon font --------------------------------------------------
    //: Material Symbols Rounded, by ligature (DankIcon writes the icon's
    //: name). Installed by install.sh; used from the system if present.
    readonly property string iconFontFile: (Quickshell.env("XDG_DATA_HOME") || (Quickshell.env("HOME") + "/.local/share"))
                                           + "/fonts/aria-download-manager/MaterialSymbolsRounded.ttf"
    readonly property string iconFontFamily: "Material Symbols Rounded"
    readonly property bool iconFontReady: iconFont.status === FontLoader.Ready
                                          || Qt.fontFamilies().indexOf(iconFontFamily) >= 0

    property FontLoader iconFont: FontLoader {
        source: "file://" + theme.iconFontFile
    }
}
