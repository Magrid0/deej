import QtQuick
import QtQuick.Shapes
import qs.Common
import qs.DCommon.Widgets

// The board in the shell's colors: up to three knobs per row, or three above two
// like on the board that this was made for
Rectangle {
    id: root

    property bool active: false
    property int count: 0
    property var raw: []
    property var values: []

    property var colorOf: index => "white"
    property var labelOf: index => ""
    property var appsOf: index => ""

    // potentiometers turn from about 7 to 5 o'clock
    readonly property real sweep: 300

    readonly property real cellWidth: (width - 2 * Theme.spacingM) / 3
    readonly property real cellHeight: 124
    readonly property int rows: Math.max(1, Math.ceil(count / 3))

    height: rows * cellHeight + 2 * Theme.spacingM
    radius: Theme.cornerRadius
    color: Theme.surfaceContainerHigh
    opacity: active ? 1 : 0.5

    StyledText {
        anchors.centerIn: parent
        visible: root.count === 0
        text: "Nothing to show yet"
        color: Theme.surfaceVariantText
    }

    Repeater {
        model: root.count

        Item {
            id: knob

            required property int index

            readonly property int row: Math.floor(index / 3)
            readonly property int rowLength: Math.min(3, root.count - row * 3)
            readonly property real fraction: (root.raw[index] ?? 0) / 1023
            readonly property real angle: root.sweep * (fraction - 0.5)

            x: (root.width - rowLength * root.cellWidth) / 2 + (index % 3) * root.cellWidth
            y: Theme.spacingM + row * root.cellHeight
            width: root.cellWidth
            height: root.cellHeight

            Item {
                id: dial

                anchors.horizontalCenter: parent.horizontalCenter
                width: 68
                height: 68

                Shape {
                    anchors.fill: parent
                    preferredRendererType: Shape.CurveRenderer

                    ShapePath {
                        strokeWidth: 4
                        strokeColor: Theme.withAlpha(Theme.surfaceText, 0.15)
                        fillColor: "transparent"
                        capStyle: ShapePath.RoundCap

                        PathAngleArc {
                            centerX: 34
                            centerY: 34
                            radiusX: 31
                            radiusY: 31
                            startAngle: -90 - root.sweep / 2
                            sweepAngle: root.sweep
                        }
                    }

                    ShapePath {
                        strokeWidth: 4
                        strokeColor: root.active && knob.fraction > 0.004 ? Theme.primary : "transparent"
                        fillColor: "transparent"
                        capStyle: ShapePath.RoundCap

                        PathAngleArc {
                            centerX: 34
                            centerY: 34
                            radiusX: 31
                            radiusY: 31
                            startAngle: -90 - root.sweep / 2
                            sweepAngle: root.sweep * knob.fraction
                        }
                    }
                }

                Rectangle {
                    anchors.centerIn: parent
                    width: 48
                    height: 48
                    radius: 24
                    color: "#1c1d1d"
                    border.width: 2
                    border.color: "#3b3d3d"
                }

                // the cap: a drop that points outwards
                Shape {
                    anchors.centerIn: parent
                    width: 48
                    height: 48
                    rotation: knob.angle
                    preferredRendererType: Shape.CurveRenderer

                    ShapePath {
                        strokeWidth: -1
                        fillColor: root.colorOf(knob.index)
                        startX: 24
                        startY: 2

                        PathLine {
                            x: 34.2
                            y: 17.9
                        }
                        PathArc {
                            x: 13.8
                            y: 17.9
                            radiusX: 12
                            radiusY: 12
                            useLargeArc: true
                        }
                        PathLine {
                            x: 24
                            y: 2
                        }
                    }
                }
            }

            StyledText {
                id: label

                anchors.top: dial.bottom
                anchors.topMargin: Theme.spacingXS
                width: parent.width
                horizontalAlignment: Text.AlignHCenter
                elide: Text.ElideRight
                wrapMode: Text.NoWrap
                font.pixelSize: Theme.fontSizeMedium
                font.weight: Font.Medium
                color: Theme.surfaceText
                text: {
                    const value = root.values[knob.index];
                    const name = root.labelOf(knob.index);
                    return root.active && value !== undefined ? name + " " + Math.round(value * 100) + "%" : name;
                }
            }

            StyledText {
                anchors.top: label.bottom
                width: parent.width - Theme.spacingS
                anchors.horizontalCenter: parent.horizontalCenter
                horizontalAlignment: Text.AlignHCenter
                elide: Text.ElideRight
                wrapMode: Text.NoWrap
                font.pixelSize: Theme.fontSizeSmall
                color: Theme.surfaceVariantText
                text: root.active ? root.appsOf(knob.index) : ""
            }
        }
    }
}
