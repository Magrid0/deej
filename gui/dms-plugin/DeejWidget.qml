import QtQuick
import QtQuick.Shapes
import Quickshell
import Quickshell.Io
import Quickshell.Wayland
import qs.Common
import qs.DCommon.Common
import qs.DCommon.Widgets
import qs.Modules.Plugins
import qs.Services

// A bar button that opens a live view of the board. Right-clicking a knob puts an
// app on it, all other settings are up to deej's window. See AGENTS.md for the messages.
//
// Everything is in this file, since a running shell doesn't notice when others
// are added or changed
PluginComponent {
    id: root

    property var board: null
    property var config: null
    property var positions: null
    property var apps: null
    property var levels: null
    property var dimming: null

    // the result of the last change, and the settings that revert it
    property string message: ""
    property var undoSettings: null

    readonly property bool running: socket.linkUp
    readonly property bool boardConnected: running && (board?.connected ?? false)

    // everything else is only needed while someone's looking
    readonly property var topics: interactionActive ? ["board", "dimming", "config", "positions", "apps", "levels"] : ["board", "dimming"]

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
            "deej.unmapped": "Others",
            "deej.brightness": "Brightness"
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

    // deej changes these from where they are, instead of making them jump to the slider's position
    function actualValue(index) {
        for (const target of config?.sliders[index]?.targets ?? []) {
            if (["deej.current", "deej.brightness"].includes(target.toLowerCase()) && apps?.targets[target]?.length > 0)
                return apps.targets[target][0].volume;
        }
        return -1;
    }

    // names are compared like deej does it
    function sameTarget(a, b) {
        const normalize = name => name.toLowerCase().replace(/[^\p{L}\p{N}]/gu, "");
        return normalize(a) === normalize(b);
    }

    function sliderOf(target) {
        for (const index in config?.sliders ?? {}) {
            if (config.sliders[index].targets.some(other => sameTarget(other, target)))
                return Number(index);
        }
        return -1;
    }

    // what can be put on a knob: the focused app, and then everything else that's playing
    function assignableApps() {
        const all = apps?.apps ?? [];
        const isFocused = app => (apps?.focused ?? []).some(focused => focused.target === app.target);
        return all.filter(isFocused).map(app => ({
                    "app": app,
                    "focused": true
                })).concat(all.filter(app => !isFocused(app)).map(app => ({
                    "app": app,
                    "focused": false
                })));
    }

    function assign(index, app) {
        const before = {};
        const after = {};
        before[index] = config?.sliders[index]?.targets ?? [];
        after[index] = before[index].filter(target => target.toLowerCase() !== "deej.brightness").concat([app.target]);

        // two knobs for the same app would just fight each other
        const previous = sliderOf(app.target);
        if (previous === index)
            return;
        if (previous !== -1) {
            before[previous] = config.sliders[previous].targets;
            after[previous] = before[previous].filter(target => !sameTarget(target, app.target));
        }

        const label = sliderLabel(index);
        change({
            "slider_mapping": after
        });
        showMessage(app.name + " is now on " + label, {
            "slider_mapping": before
        });
    }

    function showMessage(text, undo) {
        message = text;
        undoSettings = undo;
        messageTimer.restart();
    }

    function undo() {
        change(undoSettings);
        message = "";
        undoSettings = null;
    }

    function change(settings) {
        socket.send({
            "type": "set",
            "settings": settings
        });
    }

    // Beta: monitors whose brightness can't be controlled get a black layer instead, which
    // lets less light through the darker the others are. To remove this, delete everything
    // that mentions "dimming" here

    readonly property var dimmedMonitors: running ? dimming?.monitors ?? [] : []

    function stopDimming() {
        change({
            "dim_other_monitors": false
        });
        showMessage("Dimming is off", {
            "dim_other_monitors": true
        });
    }

    // How dark the layer has to be for losing as much light as a monitor does at this
    // brightness. Monitors still give about a quarter of their light at 0%, and the
    // colors on the screen aren't linear
    function dimmingOpacity(brightness) {
        const light = 0.25 + 0.75 * Math.max(0, Math.min(1, brightness));
        return 1 - Math.pow(light, 1 / 2.2);
    }

    // every bar has its own widget, but the layers would add up
    property bool drawsDimming: false

    function claimDimming() {
        if (!PluginService.getGlobalVar("deej", "dimmingWidget", null))
            PluginService.setGlobalVar("deej", "dimmingWidget", root);
        drawsDimming = PluginService.getGlobalVar("deej", "dimmingWidget", null) === root;
    }

    Component.onCompleted: claimDimming()
    Component.onDestruction: {
        if (drawsDimming)
            PluginService.setGlobalVar("deej", "dimmingWidget", null);
    }

    Connections {
        target: PluginService

        function onGlobalVarChanged(pluginId, varName) {
            if (pluginId === "deej" && varName === "dimmingWidget" && !root.drawsDimming)
                root.claimDimming();
        }
    }

    Variants {
        model: root.drawsDimming ? Quickshell.screens.filter(screen => root.dimmedMonitors.some(monitor => monitor.connector === screen.name)) : []

        PanelWindow {
            id: dimmingLayer

            required property var modelData

            screen: modelData
            visible: dimmingShade.opacity > 0.005
            color: "transparent"

            // clicks go through it
            mask: Region {}

            WlrLayershell.namespace: "dms:deej-dimming"
            WlrLayershell.layer: WlrLayer.Overlay
            WlrLayershell.exclusionMode: ExclusionMode.Ignore
            WlrLayershell.keyboardFocus: WlrKeyboardFocus.None

            anchors {
                top: true
                bottom: true
                left: true
                right: true
            }

            Rectangle {
                id: dimmingShade

                anchors.fill: parent
                color: "black"
                opacity: root.dimmingOpacity(root.dimming?.brightness ?? 1)

                Behavior on opacity {
                    NumberAnimation {
                        duration: 150
                    }
                }
            }
        }
    }

    onTopicsChanged: watch()

    Timer {
        id: messageTimer
        interval: 6000
        onTriggered: {
            root.message = "";
            root.undoSettings = null;
        }
    }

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
                case "levels":
                    root.levels = message;
                    break;
                case "dimming":
                    root.dimming = message;
                    break;
                case "result":
                    if (message.error)
                        root.showMessage("Not saved: " + message.error, null);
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
                Row {
                    spacing: Theme.spacingM

                    StyledText {
                        anchors.verticalCenter: parent.verticalCenter
                        width: Math.min(implicitWidth, 220)
                        horizontalAlignment: Text.AlignRight
                        elide: Text.ElideRight
                        wrapMode: Text.NoWrap
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceVariantText
                        text: root.message
                    }

                    StyledText {
                        anchors.verticalCenter: parent.verticalCenter
                        visible: root.undoSettings !== null
                        font.pixelSize: Theme.fontSizeSmall
                        font.weight: Font.Medium
                        color: Theme.primary
                        text: "Undo"

                        MouseArea {
                            anchors.fill: parent
                            anchors.margins: -Theme.spacingS
                            cursorShape: Qt.PointingHandCursor
                            onClicked: root.undo()
                        }
                    }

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
            }

            BoardView {
                width: parent.width
                active: root.boardConnected
                count: root.positions?.raw.length ?? 0
                raw: root.positions?.raw ?? []
                values: root.positions?.values ?? []
                levels: root.levels?.levels ?? []
                actualOf: root.actualValue
                colorOf: index => root.config?.sliders[index]?.color || "#f1eee6"
                alignmentOf: index => root.config?.sliders[index]?.alignment ?? 0
                labelOf: root.sliderLabel
                appsOf: root.sliderApps
                assignable: root.assignableApps
                sliderOf: root.sliderOf
                onAssigned: (index, app) => root.assign(index, app)
            }

            Item {
                width: parent.width
                height: visible ? 32 : 0
                visible: root.dimmedMonitors.length > 0

                StyledText {
                    anchors.left: parent.left
                    anchors.leftMargin: Theme.spacingM
                    anchors.right: stopDimmingButton.left
                    anchors.rightMargin: Theme.spacingM
                    anchors.verticalCenter: parent.verticalCenter
                    elide: Text.ElideRight
                    wrapMode: Text.NoWrap
                    font.pixelSize: Theme.fontSizeSmall
                    color: Theme.surfaceVariantText
                    text: "Dimming " + root.dimmedMonitors.map(monitor => monitor.name).join(", ") + " (beta)"
                }

                StyledText {
                    id: stopDimmingButton

                    anchors.right: parent.right
                    anchors.rightMargin: Theme.spacingM
                    anchors.verticalCenter: parent.verticalCenter
                    font.pixelSize: Theme.fontSizeSmall
                    font.weight: Font.Medium
                    color: Theme.primary
                    text: "Turn off"

                    MouseArea {
                        anchors.fill: parent
                        anchors.margins: -Theme.spacingS
                        cursorShape: Qt.PointingHandCursor
                        onClicked: root.stopDimming()
                    }
                }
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
        property var levels: []

        signal assigned(int index, var app)

        // the knob that an app is being picked for
        property int picking: -1

        property var actualOf: index => -1
        property var assignable: () => []
        property var sliderOf: target => -1
        property var colorOf: index => "white"
        property var alignmentOf: index => 0
        property var labelOf: index => ""
        property var appsOf: index => ""

        // potentiometers turn from about 7 to 5 o'clock
        readonly property real sweep: 300

        readonly property real cellWidth: (width - 2 * Theme.spacingM) / 3
        readonly property real dialSize: 82

        // the sound meter around each knob
        readonly property int meterSegments: 30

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
                readonly property real actual: view.actualOf(index)

                // meters rise immediately and fall slowly, like on a mixer
                readonly property real level: view.active ? view.levels[index] ?? 0 : 0
                property real shownLevel: 0
                readonly property int litSegments: Math.ceil(shownLevel * view.meterSegments)

                // the highest segment stays lit for a while
                property real peak: 0
                readonly property int peakSegment: Math.ceil(peak * view.meterSegments)

                onShownLevelChanged: {
                    if (shownLevel > 0 && shownLevel >= peak) {
                        peakFall.stop();
                        peak = shownLevel;
                        peakHold.restart();
                    }
                }

                Timer {
                    id: peakHold
                    interval: 1000
                    onTriggered: {
                        peakFall.from = knob.peak;
                        peakFall.duration = knob.peak * 1700;
                        peakFall.restart();
                    }
                }

                NumberAnimation {
                    id: peakFall
                    target: knob
                    property: "peak"
                    to: 0
                }

                onLevelChanged: {
                    if (level >= shownLevel) {
                        fall.stop();
                        shownLevel = level;
                    } else {
                        fall.from = shownLevel;
                        fall.to = level;
                        fall.duration = (shownLevel - level) * 670;
                        fall.restart();
                    }
                }

                NumberAnimation {
                    id: fall
                    target: knob
                    property: "shownLevel"
                }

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
                                centerX: view.dialSize / 2
                                centerY: view.dialSize / 2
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
                                centerX: view.dialSize / 2
                                centerY: view.dialSize / 2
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

                    Repeater {
                        model: view.meterSegments

                        Item {
                            id: segment

                            required property int index

                            readonly property real position: (index + 1) / view.meterSegments

                            anchors.centerIn: parent
                            rotation: view.sweep * ((index + 0.5) / view.meterSegments - 0.5)

                            Rectangle {
                                x: -width / 2
                                y: -view.dialSize / 2
                                width: 4.6
                                height: 4
                                radius: 1
                                antialiasing: true
                                color: {
                                    if (segment.index >= knob.litSegments && segment.index !== knob.peakSegment - 1)
                                        return Theme.withAlpha(Theme.surfaceText, 0.1);
                                    if (segment.position <= 0.701)
                                        return "#43c275";
                                    return segment.position <= 0.901 ? "#f0c03a" : "#ef5350";
                                }
                            }
                        }
                    }

                    // where the volume actually is, if the knob is somewhere else
                    Item {
                        anchors.centerIn: parent
                        rotation: view.sweep * (Math.min(1, knob.actual) - 0.5)
                        visible: view.active && knob.actual >= 0 && Math.abs(knob.actual - (view.values[knob.index] ?? 0)) > 0.03

                        Rectangle {
                            x: -width / 2
                            y: -31 - height / 2
                            width: 9
                            height: 9
                            radius: 4.5
                            color: Theme.surfaceText
                            border.width: 2
                            border.color: Theme.primary
                        }
                    }

                    // the cap: a drop that points outwards
                    Shape {
                        anchors.centerIn: parent
                        width: 48
                        height: 48
                        rotation: knob.angle + view.alignmentOf(knob.index)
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
                        const value = knob.actual >= 0 ? knob.actual : view.values[knob.index];
                        const name = view.labelOf(knob.index);
                        return view.active && value !== undefined ? name + " " + Math.round(value * 100) + "%" : name;
                    }
                }

                MouseArea {
                    anchors.fill: parent
                    acceptedButtons: Qt.RightButton
                    enabled: view.active
                    onClicked: view.picking = knob.index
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

        // picking an app for a knob
        Rectangle {
            anchors.fill: parent
            radius: view.radius
            color: view.color
            visible: view.picking !== -1

            // nothing below should react
            MouseArea {
                anchors.fill: parent
                acceptedButtons: Qt.AllButtons
                onClicked: view.picking = -1
            }

            StyledText {
                id: pickerTitle

                anchors.left: parent.left
                anchors.right: closePicker.left
                anchors.leftMargin: Theme.spacingM
                height: 40
                verticalAlignment: Text.AlignVCenter
                elide: Text.ElideRight
                wrapMode: Text.NoWrap
                font.pixelSize: Theme.fontSizeMedium
                font.weight: Font.Medium
                color: Theme.surfaceText
                text: view.picking === -1 ? "" : "Put on " + view.labelOf(view.picking)
            }

            DActionButton {
                id: closePicker

                anchors.right: parent.right
                anchors.rightMargin: Theme.spacingXS
                anchors.verticalCenter: pickerTitle.verticalCenter
                iconName: "close"
                onClicked: view.picking = -1
            }

            StyledText {
                anchors.centerIn: parent
                visible: picker.count === 0
                text: "Nothing is playing"
                color: Theme.surfaceVariantText
            }

            ListView {
                id: picker

                anchors.fill: parent
                anchors.topMargin: pickerTitle.height
                anchors.leftMargin: Theme.spacingS
                anchors.rightMargin: Theme.spacingS
                anchors.bottomMargin: Theme.spacingS
                clip: true
                spacing: 2
                model: view.picking === -1 ? [] : view.assignable()

                delegate: Rectangle {
                    id: row

                    required property var modelData

                    readonly property int current: view.sliderOf(modelData.app.target)
                    readonly property bool alreadyHere: current === view.picking

                    width: picker.width
                    height: 40
                    radius: Theme.cornerRadius
                    color: rowArea.containsMouse && !alreadyHere ? Theme.withAlpha(Theme.primary, 0.15) : "transparent"
                    opacity: alreadyHere ? 0.5 : 1

                    StyledText {
                        anchors.left: parent.left
                        anchors.leftMargin: Theme.spacingS
                        anchors.verticalCenter: parent.verticalCenter
                        width: parent.width * 0.5
                        elide: Text.ElideRight
                        wrapMode: Text.NoWrap
                        font.pixelSize: Theme.fontSizeMedium
                        color: Theme.surfaceText
                        text: row.modelData.app.name
                    }

                    StyledText {
                        anchors.right: parent.right
                        anchors.rightMargin: Theme.spacingS
                        anchors.verticalCenter: parent.verticalCenter
                        font.pixelSize: Theme.fontSizeSmall
                        color: Theme.surfaceVariantText
                        text: {
                            const notes = row.modelData.focused ? ["Focused"] : [];
                            if (row.alreadyHere)
                                notes.push("already here");
                            else if (row.current !== -1)
                                notes.push("now on " + view.labelOf(row.current));
                            return notes.join(", ");
                        }
                    }

                    MouseArea {
                        id: rowArea

                        anchors.fill: parent
                        hoverEnabled: true
                        enabled: !row.alreadyHere
                        cursorShape: Qt.PointingHandCursor
                        onClicked: {
                            view.assigned(view.picking, row.modelData.app);
                            view.picking = -1;
                        }
                    }
                }
            }
        }
    }
}
