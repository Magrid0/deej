"""Connection to deej's control socket. See AGENTS.md for the messages."""

import json
import os

from gi.repository import Gio, GLib, GObject

from .targets import normalize

TOPICS = ["board", "config", "positions", "apps"]

# measuring these takes some work, so they're only used while someone can see them
LIVE_TOPICS = ["levels"]
RECONNECT_SECONDS = 1

# deej changes these from where they are, instead of making them jump to the slider's position
GRADUAL_TARGETS = ("deej.current", "deej.brightness")


class Client(GObject.Object):
    """Keeps the latest message of every topic, and reconnects by itself."""

    __gsignals__ = {
        # a topic has changed, or "connection"
        "changed": (GObject.SignalFlags.RUN_FIRST, None, (str,)),
    }

    def __init__(self):
        super().__init__()
        self.path = os.path.join(GLib.get_user_runtime_dir(), "deej.sock")
        self.connection = None
        self.latest = {}
        self._live = True
        self._callbacks = {}
        self._last_id = 0
        self._connect()

    @property
    def connected(self):
        return self.connection is not None and "config" in self.latest

    def _connect(self):
        address = Gio.UnixSocketAddress.new(self.path)
        Gio.SocketClient().connect_async(address, None, self._on_connected)
        return GLib.SOURCE_REMOVE

    def _on_connected(self, client, result):
        try:
            self.connection = client.connect_finish(result)
        except GLib.Error:
            self._disconnected()
            return

        self._input = Gio.DataInputStream.new(self.connection.get_input_stream())
        self._read_line()
        self._watch()

    def _disconnected(self):
        was_connected = self.connected
        self.connection = None
        self.latest = {}

        callbacks, self._callbacks = self._callbacks, {}
        for callback in callbacks.values():
            callback("Lost the connection to deej")

        if was_connected:
            self.emit("changed", "connection")

        GLib.timeout_add_seconds(RECONNECT_SECONDS, self._connect)

    def _read_line(self):
        self._input.read_line_async(GLib.PRIORITY_DEFAULT, None, self._on_line)

    def _on_line(self, stream, result):
        try:
            line, _ = stream.read_line_finish_utf8(result)
        except GLib.Error:
            line = None

        if line is None:
            self._disconnected()
            return

        self._read_line()
        message = json.loads(line)

        if message["type"] == "result":
            callback = self._callbacks.pop(message["id"], None)
            if callback:
                callback(message["error"])
            return

        was_connected = self.connected
        self.latest[message["type"]] = message

        if self.connected and not was_connected:
            self.emit("changed", "connection")
        self.emit("changed", message["type"])

    def _send(self, message):
        try:
            data = (json.dumps(message) + "\n").encode()
            self.connection.get_output_stream().write_all(data, None)
        except GLib.Error:
            pass  # reading fails as well, and takes care of it

    def _watch(self):
        self._send({"type": "watch", "topics": TOPICS + (LIVE_TOPICS if self._live else [])})

    def set_live(self, live):
        self._live = live
        if self.connection:
            self._watch()

    def set(self, settings, callback):
        """Changes settings, and calls back with an error message (empty if it worked)."""
        if not self.connected:
            callback("deej isn't running")
            return

        self._last_id += 1
        self._callbacks[self._last_id] = callback
        self._send({"type": "set", "id": self._last_id, "settings": settings})

    # convenient access to the latest messages

    @property
    def board_connected(self):
        return self.connected and self.latest.get("board", {}).get("connected", False)

    @property
    def slider_count(self):
        """Every slider that the board has. Before knowing that, every configured one."""
        if "positions" in self.latest:
            return len(self.latest["positions"]["raw"])
        return max((int(slider) + 1 for slider in self.latest.get("config", {}).get("sliders", {})), default=0)

    def slider(self, index):
        empty = {"targets": [], "name": "", "color": "", "alignment": 0}
        return self.latest.get("config", {}).get("sliders", {}).get(str(index), empty)

    def position(self, index):
        """Returns the raw value and the resulting volume, or None."""
        positions = self.latest.get("positions")
        if positions is None or index >= len(positions["raw"]):
            return None
        return positions["raw"][index], positions["values"][index]

    def actual_value(self, index):
        """The actual volume or brightness, for sliders where that can be different from their position."""
        for target in self.slider(index)["targets"]:
            if target.lower() in GRADUAL_TARGETS and self.target_apps(target):
                return self.target_apps(target)[0]["volume"]
        return None

    @property
    def levels(self):
        return self.latest.get("levels", {}).get("levels", [])

    def slider_of(self, target):
        for index in range(self.slider_count):
            if any(normalize(target) == normalize(other) for other in self.slider(index)["targets"]):
                return index
        return None

    def target_apps(self, target):
        return self.latest.get("apps", {}).get("targets", {}).get(target, [])

    def playing_apps(self):
        return self.latest.get("apps", {}).get("apps", [])

    def recent_apps(self):
        """Apps that aren't playing anymore, latest first."""
        return self.latest.get("apps", {}).get("recent", [])
