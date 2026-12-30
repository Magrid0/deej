import QtQuick
import QtQuick.Shapes
import Quickshell
import Quickshell.Io
import qs.Common
import qs.DCommon.Common
import qs.DCommon.Widgets
import qs.Modules.Plugins

// A bar button that opens a live view of the board. Changing settings is up to
// deej's window. See AGENTS.md for the messages.
//
// Everything is in this file, since a running shell doesn't notice when others
// are added or changed
PluginComponent {
    id: root

    property var board: null
    property var config: null
    property var positions: null
    property var apps: null

    readonly property bool running: socket.linkUp
    readonly property bool boardConnected: running && (board?.connected ?? false)

    // everything else is only needed while someone's looking
    readonly property var topics: interactionActive ? ["board", "config", "positions", "apps"] : ["board"]

    readonly property string status: {
        if (!running)
            return "deej isn't running";
        if (!boardConnected)
            return "The board isn't connected";
        return "";
    }

    function watch() {
        if (socket.linkUp)
            socket.send({
                "type": "watch",
                "topics": topics
            });
    }

    function sliderLabel(index) {
        const slider = config?.sliders[index];
        if (slider?.name)
            return slider.name;
        if (!slider || slider.targets.length === 0)
            return "Knob " + (index + 1);

        const names = {
            "master": "Master",
            "mic": "Mic",
            "deej.current": "Current",
            "deej.unmapped": "Others"
        };
        const target = slider.targets[0].replace(/\.exe$/, "");
        return names[target.toLowerCase()] || target.charAt(0).toUpperCase() + target.slice(1);
    }

    // the apps that a slider controls right now, unless its label says the same already
    function sliderApps(index) {
        const names = [];
        for (const target of config?.sliders[index]?.targets ?? []) {
            if (target.toLowerCase() === "master" || target.toLowerCase() === "mic")
                continue;
            for (const app of apps?.targets[target] ?? []) {
                if (!names.includes(app.name))
                    names.push(app.name);
            }
        }
        const text = names.join(", ");
        return text.toLowerCase() === sliderLabel(index).toLowerCase() ? "" : text;
    }

    onTopicsChanged: watch()

    layerNamespacePlugin: "deej"
    horizontalBarPill: knobPill
    verticalBarPill: knobPill
    pillIconColor: boardConnected ? Theme.widgetIconColor : Theme.withAlpha(Theme.widgetIconColor, 0.4)

    // a knob seen from above, inside of its scale
    component KnobIcon: Item {
        id: icon

        property real size: 18
        property color color: "white"

        implicitWidth: size
        implicitHeight: size

        // drawn in a 24x24 grid, around the middle of the knob
        Item {
            x: icon.size / 2
            y: icon.size * 12.6 / 24
            scale: icon.size / 24

            Shape {
                preferredRendererType: Shape.CurveRenderer

                ShapePath {
                    strokeWidth: 1.7
                    strokeColor: icon.color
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
                    fillColor: icon.color

                    PathSvg {
                        path: "M 1.1 -6.913 A 7 7 0 1 1 -1.1 -6.913 L -1.1 -2 A 1.1 1.1 0 0 0 1.1 -2 Z"
                    }
                }
            }
        }
    }

    Component {
        id: knobPill

        KnobIcon {
            size: root.iconSize > 0 ? root.iconSize : Theme.iconSizeSmall
            color: root.pillIconColor
        }
    }

    DSocket {
        id: socket

        path: Quickshell.env("XDG_RUNTIME_DIR") + "/deej.sock"
        connected: true
        reconnectMaxMs: 5000

        onConnectionStateChanged: {
            if (linkUp) {
                root.watch();
            } else {
                root.board = null;
            }
        }

        parser: SplitParser {
            onRead: line => {
                const message = JSON.parse(line);
                switch (message.type) {
                case "board":
                    root.board = message;
                    break;
                case "config":
                    root.config = message;
                    break;
                case "positions":
                    root.positions = message;
                    break;
                case "apps":
                    root.apps = message;
                    break;
                }
            }
        }
    }

    popoutWidth: 420

    popoutContent: Component {
        PopoutComponent {
            id: popout

            headerText: "deej"
            detailsText: root.status

            headerActions: Component {
                DActionButton {
                    iconName: "settings"
                    tooltipText: "Settings"
                    onClicked: {
                        Quickshell.execDetached(["deej-gui"]);
                        if (popout.closePopout)
                            popout.closePopout();
                    }
                }
            }

            BoardView {
                width: parent.width
                active: root.boardConnected
                count: root.positions?.raw.length ?? 0
                raw: root.positions?.raw ?? []
                values: root.positions?.values ?? []
                colorOf: index => root.config?.sliders[index]?.color || "#f1eee6"
                labelOf: root.sliderLabel
                appsOf: root.sliderApps
            }
        }
    }

    // The board in the shell's colors: up to three knobs per row, or three above two
    // like on the board that this was made for
    component BoardView: Rectangle {
        id: view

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
        readonly property real dialSize: 68
        readonly property real labelHeight: Math.round(Theme.fontSizeMedium * 1.4)
        readonly property real appsHeight: Math.round(Theme.fontSizeSmall * 1.4)
        readonly property real cellHeight: dialSize + Theme.spacingXS + labelHeight + appsHeight
        readonly property real rowSpacing: Theme.spacingM
        readonly property int rows: Math.max(1, Math.ceil(count / 3))

        // the last row often has no apps below its labels, so leave that line out when centering the knobs
        readonly property bool lastRowHasApps: {
            for (let index = (rows - 1) * 3; index < count; index++) {
                if (active && appsOf(index))
                    return true;
            }
            return false;
        }
        readonly property real contentHeight: rows * (cellHeight + rowSpacing) - rowSpacing
        property real contentTop: (height - contentHeight + (lastRowHasApps ? 0 : appsHeight)) / 2

        Behavior on contentTop {
            NumberAnimation {
                duration: Theme.shortDuration
            }
        }

        height: contentHeight + 2 * Theme.spacingM
        radius: Theme.cornerRadius
        color: Theme.surfaceContainerHigh
        opacity: active ? 1 : 0.5

        StyledText {
            anchors.centerIn: parent
            visible: view.count === 0
            text: "Nothing to show yet"
            color: Theme.surfaceVariantText
        }

        Repeater {
            model: view.count

            Item {
                id: knob

                required property int index

                readonly property int row: Math.floor(index / 3)
                readonly property int rowLength: Math.min(3, view.count - row * 3)
                readonly property real fraction: (view.raw[index] ?? 0) / 1023
                readonly property real angle: view.sweep * (fraction - 0.5)

                x: (view.width - rowLength * view.cellWidth) / 2 + (index % 3) * view.cellWidth
                y: view.contentTop + row * (view.cellHeight + view.rowSpacing)
                width: view.cellWidth
                height: view.cellHeight

                Item {
                    id: dial

                    anchors.horizontalCenter: parent.horizontalCenter
                    width: view.dialSize
                    height: view.dialSize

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
                                startAngle: -90 - view.sweep / 2
                                sweepAngle: view.sweep
                            }
                        }

                        ShapePath {
                            strokeWidth: 4
                            strokeColor: view.active && knob.fraction > 0.004 ? Theme.primary : "transparent"
                            fillColor: "transparent"
                            capStyle: ShapePath.RoundCap

                            PathAngleArc {
                                centerX: 34
                                centerY: 34
                                radiusX: 31
                                radiusY: 31
                                startAngle: -90 - view.sweep / 2
                                sweepAngle: view.sweep * knob.fraction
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
                            fillColor: view.colorOf(knob.index)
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
                    height: view.labelHeight
                    verticalAlignment: Text.AlignVCenter
                    horizontalAlignment: Text.AlignHCenter
                    elide: Text.ElideRight
                    wrapMode: Text.NoWrap
                    font.pixelSize: Theme.fontSizeMedium
                    font.weight: Font.Medium
                    color: Theme.surfaceText
                    text: {
                        const value = view.values[knob.index];
                        const name = view.labelOf(knob.index);
                        return view.active && value !== undefined ? name + " " + Math.round(value * 100) + "%" : name;
                    }
                }

                StyledText {
                    anchors.top: label.bottom
                    width: parent.width - Theme.spacingS
                    height: view.appsHeight
                    verticalAlignment: Text.AlignVCenter
                    anchors.horizontalCenter: parent.horizontalCenter
                    horizontalAlignment: Text.AlignHCenter
                    elide: Text.ElideRight
                    wrapMode: Text.NoWrap
                    font.pixelSize: Theme.fontSizeSmall
                    color: Theme.surfaceVariantText
                    text: view.active ? view.appsOf(knob.index) : ""
                }
            }
        }
    }
}
