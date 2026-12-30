"""The window itself, which edits whichever knob is selected."""

import sys

import gi

gi.require_version("Gtk", "4.0")
gi.require_version("Adw", "1")

from gi.repository import Adw, Gdk, Gio, GLib, Gtk  # noqa: E402

from .board import DEFAULT_CAP_COLOR, Board  # noqa: E402
from .client import Client  # noqa: E402
from .targets import BRIGHTNESS, SPECIAL_TARGETS, normalize, slider_label, target_icon, target_name  # noqa: E402

APP_ID = "io.github.magrid0.deej"

NOISE_LEVELS = [
    ("low", "Low: every small movement counts"),
    ("default", "Normal"),
    ("high", "High: for knobs that jump around"),
]


def percentage(volume):
    return f"{round(volume * 100)}%"


def icon_button(icon, tooltip, on_click):
    button = Gtk.Button(icon_name=icon, tooltip_text=tooltip, valign=Gtk.Align.CENTER, css_classes=["flat"])
    button.connect("clicked", lambda _button: on_click())
    return button


class RowGroup(Adw.PreferencesGroup):
    """A group whose rows get replaced as a whole."""

    def __init__(self, **kwargs):
        super().__init__(**kwargs)
        self.rows = []

    def set_rows(self, rows):
        for row in self.rows:
            self.remove(row)
        for row in rows:
            self.add(row)
        self.rows = rows


class AddDialog(Adw.Dialog):
    """Picks something for a knob to control."""

    def __init__(self, client, slider, on_pick):
        super().__init__(title="Add to this knob", content_width=420, content_height=560)
        self.client = client
        self.slider = slider
        self.on_pick = on_pick
        self._shown = None

        self.search = Gtk.SearchEntry(placeholder_text="Search, or type an app's name", hexpand=True)
        self.search.connect("search-changed", lambda _entry: self.update())
        self.search.connect("activate", lambda _entry: self._pick_first())
        header = Adw.HeaderBar(title_widget=self.search)

        self.playing = RowGroup(title="Playing now")
        self.special = RowGroup(title="Other things to control")
        self.other = RowGroup(title="By name")

        page = Adw.PreferencesPage()
        for group in (self.playing, self.other, self.special):
            page.add(group)

        view = Adw.ToolbarView(content=page)
        view.add_top_bar(header)
        self.set_child(view)

        handler = client.connect("changed", lambda _client, topic: topic == "apps" and self.update())
        self.connect("closed", lambda _dialog: client.disconnect(handler))
        self.update()
        self.search.grab_focus()

    def _candidates(self):
        """Returns (target, name, description) for each group."""
        query = self.search.get_text().strip()

        def matches(*names):
            return any(normalize(query) in normalize(name) for name in names)

        playing = [
            (app["target"], app["name"], "")
            for app in self.client.playing_apps()
            if matches(app["name"], app["target"])
        ]
        special = [
            (target, name, description)
            for target, (name, label, description, _icon) in SPECIAL_TARGETS.items()
            if matches(name, label, target)
        ]
        other = []
        if query and not any(normalize(query) == normalize(target) for target, _, _ in playing + special):
            other = [(query, query, "Works once an app with this name plays something")]

        return playing, special, other

    def update(self):
        candidates = self._candidates()
        if candidates == self._shown:
            return
        self._shown = candidates

        playing, special, other = ([self._row(*candidate) for candidate in group] for group in candidates)

        if not playing and not self.search.get_text():
            playing = [Adw.ActionRow(title="Nothing is playing", subtitle="Play something in an app for it to show up here")]

        for group, rows in ((self.playing, playing), (self.special, special), (self.other, other)):
            group.set_rows(rows)
            group.set_visible(bool(rows))

    def _row(self, target, name, description):
        row = Adw.ActionRow(title=GLib.markup_escape_text(name), activatable=True)
        row.add_prefix(Gtk.Image(gicon=target_icon(target), pixel_size=24))

        current = self.client.slider_of(target)
        if current == self.slider:
            description = "Already on this knob"
            row.set_sensitive(False)
        elif current is not None:
            description = f"Moves here from {slider_label(self.client.slider(current), current)}"

        row.set_subtitle(GLib.markup_escape_text(description))
        row.connect("activated", lambda _row: self._pick(target))
        return row

    def _pick(self, target):
        self.on_pick(target, self.client.slider_of(target))
        self.close()

    def _pick_first(self):
        playing, special, other = self._candidates()
        for target, _, _ in playing + other + special:
            if self.client.slider_of(target) != self.slider:
                self._pick(target)
                return


class SettingsDialog(Adw.PreferencesDialog):
    def __init__(self, client, change):
        super().__init__(title="Board settings", content_width=460)
        self.client = client
        self.change = change
        self._updating = False

        page = Adw.PreferencesPage()
        self.add(page)

        knobs = Adw.PreferencesGroup(title="Knobs")
        page.add(knobs)

        self.invert = Adw.SwitchRow(title="Reverse direction", subtitle="Turning right makes it quieter")
        self.invert.connect("notify::active", self._on_invert)
        knobs.add(self.invert)

        self.noise = Adw.ComboRow(title="Noise reduction", model=Gtk.StringList.new([name for _, name in NOISE_LEVELS]))
        self.noise.connect("notify::selected", self._on_noise)
        knobs.add(self.noise)

        connection = Adw.PreferencesGroup(title="Connection")
        page.add(connection)

        self.ports = []
        self.port = Adw.ComboRow(title="Port")
        self.port.connect("notify::selected", self._on_port)
        connection.add(self.port)

        self.version = Adw.ActionRow(title="Version", css_classes=["property"])
        connection.add(self.version)

        handler = client.connect("changed", lambda _client, topic: topic in ("board", "config") and self.update())
        self.connect("closed", lambda _dialog: client.disconnect(handler))
        self.update()

    def update(self):
        config, board = self.client.latest.get("config"), self.client.latest.get("board")
        if not config or not board:
            return

        self._updating = True
        self.invert.set_active(config["invert_sliders"])
        self.noise.set_selected([level for level, _ in NOISE_LEVELS].index(config["noise_reduction"]))

        ports = [("auto", "Automatic")] + [(port["path"], port["name"]) for port in board["ports"]]
        if config["com_port"] not in [path for path, _ in ports]:
            ports.append((config["com_port"], config["com_port"]))
        if ports != self.ports:
            self.ports = ports
            self.port.set_model(Gtk.StringList.new([name for _, name in ports]))
        self.port.set_selected([path for path, _ in ports].index(config["com_port"]))
        self.port.set_subtitle(GLib.markup_escape_text(board["port"] if board["connected"] else board["problem"]))

        self.version.set_subtitle(GLib.markup_escape_text(board["version"].removeprefix("Version ")) or "Unknown")
        self._updating = False

    def _on_invert(self, row, _property):
        if not self._updating:
            self.change({"invert_sliders": row.get_active()})

    def _on_noise(self, row, _property):
        if not self._updating:
            self.change({"noise_reduction": NOISE_LEVELS[row.get_selected()][0]})

    def _on_port(self, row, _property):
        if not self._updating:
            self.change({"com_port": self.ports[row.get_selected()][0]})


class Window(Adw.ApplicationWindow):
    def __init__(self, app):
        super().__init__(application=app, title="deej", default_width=1040, default_height=600)
        self.set_size_request(360, 480)
        self.client = Client()
        self._shown_targets = None
        self._updating = False

        self.board = Board()
        self.board.connect("knob-selected", lambda _board, _index: self.update_knob())

        self.banner = Adw.Banner(title="deej isn't running", button_label="Start")
        self.banner.connect("button-clicked", lambda _banner: self.start_deej())

        self.settings_button = icon_button("emblem-system-symbolic", "Board settings", self.show_settings)
        header = Adw.HeaderBar()
        header.pack_end(self.settings_button)

        self.content = Gtk.Box(spacing=0)
        self.content.append(self._padded(self.board))
        self.content.append(self._build_panel())

        self.toasts = Adw.ToastOverlay(child=self.content)
        view = Adw.ToolbarView(content=self.toasts)
        view.add_top_bar(header)
        view.add_top_bar(self.banner)
        self.set_content(view)

        # the panel goes below the board if there's not enough space next to it
        narrow = Adw.Breakpoint.new(Adw.BreakpointCondition.parse("max-width: 800sp"))
        narrow.add_setter(self.content, "orientation", Gtk.Orientation.VERTICAL)
        narrow.add_setter(self.panel, "width-request", -1)
        self.add_breakpoint(narrow)

        self.client.connect("changed", self._on_changed)
        self.connect("notify::suspended", lambda *_: self.client.set_live(not self.is_suspended()))
        self.update()

    def _padded(self, child):
        box = Gtk.Box(margin_top=12, margin_bottom=12, margin_start=12, margin_end=12)
        box.append(child)
        return box

    def _build_panel(self):
        page = Adw.PreferencesPage(vexpand=True)

        self.targets = RowGroup(title="Controls")
        self.add_button = Gtk.Button(
            child=Adw.ButtonContent(icon_name="list-add-symbolic", label="Add"),
            css_classes=["flat"],
            valign=Gtk.Align.CENTER,
        )
        self.add_button.connect("clicked", lambda _button: self.show_add())
        self.targets.set_header_suffix(self.add_button)
        page.add(self.targets)

        looks = Adw.PreferencesGroup(title="Label")
        page.add(looks)

        self.name = Adw.EntryRow(title="Name", show_apply_button=True)
        self.name.connect("apply", self._on_name)
        looks.add(self.name)

        self.color = Gtk.ColorDialogButton(
            dialog=Gtk.ColorDialog(title="Cap color", with_alpha=False), valign=Gtk.Align.CENTER
        )
        self.color.connect("notify::rgba", self._on_color)
        self.color_reset = icon_button("edit-undo-symbolic", "Back to white", lambda: self._set_color(""))
        color_row = Adw.ActionRow(title="Cap color")
        color_row.add_suffix(self.color_reset)
        color_row.add_suffix(self.color)
        looks.add(color_row)

        reading = Adw.PreferencesGroup(title="Reading")
        page.add(reading)
        self.reading = Adw.ActionRow(title="From the board", subtitle="0 to 1023")
        self.reading_value = Gtk.Label(css_classes=["numeric", "title-4"])
        self.reading.add_suffix(self.reading_value)
        reading.add(self.reading)

        self.panel = page
        page.set_size_request(380, -1)
        return page

    # showing what deej tells us

    @property
    def selected(self):
        return self.board.selected

    def _on_changed(self, _client, topic):
        if topic == "positions":
            self.update_board()
            self.update_reading()
        elif topic == "apps":
            self.update_board()
            self.update_targets()
        elif topic == "levels":
            self.board.set_levels(self.client.levels)
        else:
            self.update()

    def update(self):
        connected, board_connected = self.client.connected, self.client.board_connected

        if not connected:
            self.banner.set_title("deej isn't running")
            self.banner.set_button_label("Start")
        elif not board_connected:
            self.banner.set_title(self._board_problem())
            self.banner.set_button_label(None)
        self.banner.set_revealed(not connected or not board_connected)

        self.settings_button.set_sensitive(connected)
        self.panel.set_sensitive(connected)
        self.update_board()
        self.update_reading()

        # without a connection, this keeps showing the last known settings
        if connected:
            self.update_knob()

    def _board_problem(self):
        problem = self.client.latest.get("board", {}).get("problem", "")
        if not problem:
            return "Connecting to the board…"
        if "no USB serial devices" in problem or "no such file" in problem or "no matching USB" in problem:
            return "The board isn't plugged in"
        if "busy" in problem:
            return "Another program is using the board"
        return f"Can't reach the board: {problem}"

    def update_board(self):
        knobs = []

        # keep showing the board (greyed out) while there's no connection
        if not self.client.connected and self.board.knobs:
            self.board.set_knobs(self.board.knobs, False)
            return

        for index in range(self.client.slider_count):
            slider = self.client.slider(index)
            raw, volume = self.client.position(index) or (None, None)
            knobs.append(
                {
                    "label": slider_label(slider, index),
                    "color": slider["color"],
                    "raw": raw,
                    "volume": volume,
                    "actual": self.client.actual_value(index),
                }
            )

        self.board.set_knobs(knobs, self.client.board_connected)

    def update_knob(self):
        slider = self.client.slider(self.selected)
        self._updating = True

        # don't overwrite a name while it's being typed
        if not self.name.get_focus_child() or self._shown_knob != self.selected:
            self.name.set_text(slider["name"])

        rgba = Gdk.RGBA()
        rgba.parse(slider["color"] or DEFAULT_CAP_COLOR)
        self.color.set_rgba(rgba)
        self.color_reset.set_visible(bool(slider["color"]))

        self._shown_knob = self.selected
        self._updating = False

        self.update_targets()
        self.update_reading()

    _shown_knob = None

    def update_reading(self):
        raw, _ = self.client.position(self.selected) or (None, None)
        self.reading_value.set_label("–" if raw is None or not self.client.board_connected else str(raw))

    def update_targets(self):
        slider = self.client.slider(self.selected)
        shown = (self.selected, slider["targets"])

        # rows stay the same while just their volume changes, so that they can be used in the meantime
        if shown != self._shown_targets:
            self._shown_targets = shown
            self.targets.set_rows([self._target_row(target) for target in slider["targets"]] or [
                Adw.ActionRow(title="Nothing yet", subtitle="Add an app for this knob to control")
            ])

        for target, row in zip(slider["targets"], self.targets.rows):
            apps = self.client.target_apps(target)
            row.set_title(GLib.markup_escape_text(target_name(target, apps)))
            row.set_subtitle(GLib.markup_escape_text(self._target_status(target, apps)))

    def _target_row(self, target):
        row = Adw.ActionRow(tooltip_text=target)
        row.add_prefix(Gtk.Image(gicon=target_icon(target), pixel_size=24))
        row.add_suffix(icon_button("user-trash-symbolic", "Remove", lambda: self.remove_target(target)))
        return row

    def _target_status(self, target, apps):
        if target.lower() in ("deej.current", "deej.unmapped", BRIGHTNESS):
            if apps:
                return ", ".join(f"{app['name']} at {percentage(app['volume'])}" for app in apps)
            if target.lower() == BRIGHTNESS:
                return "No monitor can be controlled, or ddcutil isn't installed"
            if target.lower() != "deej.current":
                return "Nothing is playing"
            for app in self.client.latest.get("apps", {}).get("focused", []):
                slider = self.client.slider_of(app["target"])
                if slider is not None:
                    return f"{app['name']} has its own knob: {slider_label(self.client.slider(slider), slider)}"
            return "The focused window isn't playing anything"
        if not apps:
            return "Not available" if target.lower() in SPECIAL_TARGETS else "Not playing anything"
        return f"At {percentage(apps[0]['volume'])}"

    # changing things

    def change(self, settings, description=None, undo=None):
        """Saves settings, and offers to undo that if possible."""

        def on_result(error):
            if error:
                self.toasts.add_toast(Adw.Toast(title=GLib.markup_escape_text(f"Not saved: {error}")))
                self._shown_targets = None
                self.update()
            elif description:
                toast = Adw.Toast(title=GLib.markup_escape_text(description), button_label="Undo", timeout=5)
                toast.connect("button-clicked", lambda _toast: self.change(undo))
                self.toasts.add_toast(toast)

        self.client.set(settings, on_result)

    def _targets_without(self, slider, target):
        return [other for other in self.client.slider(slider)["targets"] if normalize(other) != normalize(target)]

    def remove_target(self, target):
        before = self.client.slider(self.selected)["targets"]
        self.change(
            {"slider_mapping": {self.selected: self._targets_without(self.selected, target)}},
            f"Removed {target_name(target)}",
            {"slider_mapping": {self.selected: before}},
        )

    def add_target(self, slider, target, previous_slider):
        before = {slider: self.client.slider(slider)["targets"]}

        # a volume and the brightness make no sense on the same knob, so they replace each other
        after = {slider: [other for other in before[slider] if BRIGHTNESS not in (other.lower(), target)] + [target]}

        # two knobs for the same app would just fight each other
        if previous_slider is not None:
            before[previous_slider] = self.client.slider(previous_slider)["targets"]
            after[previous_slider] = self._targets_without(previous_slider, target)

        self.change({"slider_mapping": after}, f"Added {target_name(target)}", {"slider_mapping": before})

    def _on_name(self, row):
        if not self._updating:
            self.change({"slider_names": {self.selected: row.get_text()}})

    def _on_color(self, button, _property):
        if not self._updating:
            rgba = button.get_rgba()
            self._set_color("#" + "".join(f"{round(c * 255):02x}" for c in (rgba.red, rgba.green, rgba.blue)))

    def _set_color(self, value):
        self.change({"slider_colors": {self.selected: value}})

    def show_add(self):
        slider = self.selected
        AddDialog(self.client, slider, lambda target, previous: self.add_target(slider, target, previous)).present(self)

    def show_settings(self):
        SettingsDialog(self.client, self.change).present(self)

    def start_deej(self):
        process = Gio.Subprocess.new(["systemctl", "--user", "start", "deej.service"], Gio.SubprocessFlags.STDERR_PIPE)

        def on_done(process, result):
            _, _, error = process.communicate_utf8_finish(result)
            if not process.get_successful():
                self.toasts.add_toast(Adw.Toast(title=GLib.markup_escape_text(error.strip() or "deej didn't start")))

        process.communicate_utf8_async(None, None, on_done)


class App(Adw.Application):
    def __init__(self):
        super().__init__(application_id=APP_ID)

    def do_activate(self):
        (self.get_active_window() or Window(self)).present()


def main():
    return App().run(sys.argv)
