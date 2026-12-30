import QtQuick
import QtQuick.Shapes

// A knob seen from above, inside of its scale
Item {
    id: root

    property real size: 18
    property color color: "white"

    implicitWidth: size
    implicitHeight: size

    // drawn in a 24x24 grid, around the middle of the knob
    Item {
        x: root.size / 2
        y: root.size * 12.6 / 24
        scale: root.size / 24

        Shape {
            preferredRendererType: Shape.CurveRenderer

            ShapePath {
                strokeWidth: 1.7
                strokeColor: root.color
                fillColor: "transparent"
                capStyle: ShapePath.RoundCap

                PathAngleArc {
                    radiusX: 10.6
                    radiusY: 10.6
                    startAngle: 120
                    sweepAngle: 300
                }
            }
        }

        // a disc with a notch for its pointer
        Shape {
            rotation: 40
            transformOrigin: Item.TopLeft
            preferredRendererType: Shape.CurveRenderer

            ShapePath {
                strokeWidth: -1
                fillColor: root.color

                PathSvg {
                    path: "M 1.1 -6.913 A 7 7 0 1 1 -1.1 -6.913 L -1.1 -2 A 1.1 1.1 0 0 0 1.1 -2 Z"
                }
            }
        }
    }
}
