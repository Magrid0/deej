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

    // a knob seen from above, inside of its scale. this is in here since a running
    // shell only finds files that were there already when it first loaded the plugin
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
}
