"""Connection to deej's control socket. See AGENTS.md for the messages."""

import json
import os

from gi.repository import Gio, GLib, GObject

TOPICS = ["board", "config", "positions", "apps"]
RECONNECT_SECONDS = 1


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
        self._send({"type": "watch", "topics": TOPICS})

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
        empty = {"targets": [], "name": "", "color": ""}
        return self.latest.get("config", {}).get("sliders", {}).get(str(index), empty)

    def position(self, index):
        """Returns the raw value and the resulting volume, or None."""
        positions = self.latest.get("positions")
        if positions is None or index >= len(positions["raw"]):
            return None
        return positions["raw"][index], positions["values"][index]

    def target_apps(self, target):
        return self.latest.get("apps", {}).get("targets", {}).get(target, [])

    def playing_apps(self):
        return self.latest.get("apps", {}).get("apps", [])
