import QtQuick
import QtQuick.Effects
import qs.Common

//: Fading scroll edges that work on any background. DMS's own fade
//: (fadeEdges) paints a gradient in the surface colour over the content,
//: which on a translucent, blurred window is a dark band rather than a fade.
//: This fades the content itself, through an alpha mask, so whatever is
//: behind the window shows through. Like DMS's, each edge ramps in with the
//: distance there is left to scroll.
//:
//:     DankFlickable {
//:         id: flick
//:         fadeEdges: false
//:         layer.enabled: contentHeight > height + 1 && GraphicsInfo.api !== GraphicsInfo.Software
//:         layer.effect: EdgeFade { target: flick }
//:     }
//:
//: MultiEffect needs a GPU scene graph: under the software renderer (no GL,
//: some VMs) the layer draws nothing, so the fade is left off there.
MultiEffect {
    id: effect

    required property Flickable target
    property real length: Theme.spacingXL

    readonly property real topStrength: Math.min(1, Math.max(0, (target.contentY - target.originY) / length))
    readonly property real bottomStrength: Math.min(1, Math.max(0, (target.originY + target.contentHeight - target.height - target.contentY) / length))
    readonly property real edge: height > 0 ? Math.min(0.5, length / height) : 0

    maskEnabled: true
    maskSource: mask
    // A soft mask: its alpha is used as it is, not cut at a threshold.
    maskThresholdMin: 0
    maskSpreadAtMin: 1

    Item {
        id: mask

        width: effect.width
        height: effect.height
        visible: false
        layer.enabled: true

        Rectangle {
            anchors.fill: parent
            gradient: Gradient {
                GradientStop {
                    position: 0
                    color: Qt.rgba(1, 1, 1, 1 - effect.topStrength)
                }
                GradientStop {
                    position: effect.edge
                    color: "white"
                }
                GradientStop {
                    position: 1 - effect.edge
                    color: "white"
                }
                GradientStop {
                    position: 1
                    color: Qt.rgba(1, 1, 1, 1 - effect.bottomStrength)
                }
            }
        }
    }
}
