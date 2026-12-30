"""A live drawing of the board: a grey junction box with three knobs above two."""

import math

from gi.repository import Adw, Gdk, GLib, GObject, Graphene, Gsk, Gtk, Pango

# everything is drawn in millimeters. the actual box is about 190 x 140 mm
WIDTH, HEIGHT = 190, 140
MARGIN = 5

# knob centers as a fraction of the lid, for the board that this was made for
FIVE_KNOBS = [(0.18, 0.27), (0.50, 0.27), (0.82, 0.27), (0.34, 0.65), (0.66, 0.65)]

# potentiometers turn from about 7 to 5 o'clock
SWEEP = 300

# the sound meter around each knob, up to which level its segments have which color
METER_SEGMENTS = 30
METER_COLORS = [(0.7, "#2fae5e"), (0.9, "#e8b01c"), (1, "#e0413f")]
METER_FALL_PER_SECOND = 1.5

# the highest segment stays lit for a while
PEAK_HOLD_SECONDS = 1
PEAK_FALL_PER_SECOND = 0.6

MAX_FRAMES_PER_SECOND = 32

# how far the actual value has to be from the knob to be marked
MIN_MARKED_DIFFERENCE = 0.03

DEFAULT_CAP_COLOR = "#f1eee6"
HIGHLIGHT_SECONDS = 0.9

# how much a raw value has to change to count as someone turning the knob
TURN_THRESHOLD = 8

# about one degree
MIN_VISIBLE_CHANGE = 4


def color(value, alpha=1.0):
    rgba = Gdk.RGBA()
    rgba.parse(value)
    rgba.alpha = alpha
    return rgba


def point(x, y):
    return Graphene.Point().init(x, y)


def rect(x, y, width, height):
    return Graphene.Rect().init(x, y, width, height)


def knob_positions(count):
    if count == 5:
        return FIVE_KNOBS

    rows = [min(3, count - start) for start in range(0, count, 3)]
    return [
        ((column + 0.5) / row_length, (row + 0.44) / len(rows))
        for row, row_length in enumerate(rows)
        for column in range(row_length)
    ]


def alignment_for_pointing_up(raw):
    """By how many degrees a knob is turned to the right on its shaft, if it points up at this position."""
    return round(SWEEP / 2 - SWEEP * raw / 1023)


class Board(Gtk.Widget):
    __gtype_name__ = "DeejBoard"

    __gsignals__ = {
        "knob-selected": (GObject.SignalFlags.RUN_FIRST, None, (int,)),
        "knob-clicked": (GObject.SignalFlags.RUN_FIRST, None, (int,)),
    }

    def __init__(self):
        super().__init__(hexpand=True, vexpand=True, focusable=True)
        self.set_cursor_from_name("default")
        self.update_property([Gtk.AccessibleProperty.LABEL], ["Board"])

        self.knobs = []  # dicts with label, color, alignment, raw, volume, actual
        self.active = False
        self.selected = 0
        self.shows_selection = True
        self._segment_paths = {}
        self._segment_stroke = Gsk.Stroke.new(2)
        self._levels = []
        self._shown_levels = {}
        self._peaks = {}  # by knob: [level, seconds left to hold it]
        self._last_frame = None
        self._turned_at = {}
        self._turn_start = {}
        self._tick = 0

        click = Gtk.GestureClick()
        click.connect("released", self._on_click)
        self.add_controller(click)

        motion = Gtk.EventControllerMotion()
        motion.connect("motion", self._on_motion)
        self.add_controller(motion)

        keys = Gtk.EventControllerKey()
        keys.connect("key-pressed", self._on_key)
        self.add_controller(keys)

    # state

    def set_knobs(self, knobs, active):
        for index, knob in enumerate(knobs):
            start = self._turn_start.setdefault(index, knob["raw"])
            if knob["raw"] is None or start is None:
                self._turn_start[index] = knob["raw"]
            elif abs(knob["raw"] - start) >= TURN_THRESHOLD:
                self._turn_start[index] = knob["raw"]
                if active and self.active:
                    self._highlight(index)

        # values from the board are never entirely still, so don't redraw for invisible differences
        if active != self.active or self._looks_different(knobs):
            self.knobs = knobs
            self.active = active
            self.queue_draw()

    def _looks_different(self, knobs):
        def look(knob):
            return *(knob[key] for key in ("label", "color", "alignment", "volume", "actual")), knob["raw"] is None

        return len(knobs) != len(self.knobs) or any(
            look(new) != look(old) or abs((new["raw"] or 0) - (old["raw"] or 0)) >= MIN_VISIBLE_CHANGE
            for new, old in zip(knobs, self.knobs)
        )

    def select(self, index):
        if index != self.selected and 0 <= index < len(self.knobs):
            self.selected = index
            self.queue_draw()
            self.emit("knob-selected", index)

    def set_shows_selection(self, shows_selection):
        self.shows_selection = shows_selection
        self.queue_draw()

    def _highlight(self, index):
        self._turned_at[index] = GLib.get_monotonic_time()
        self._animate()

    def set_levels(self, levels):
        self._levels = levels
        if any(levels):
            self._animate()

    def _animate(self):
        if not self._tick:
            self._last_frame = None
            self._tick = self.add_tick_callback(self._on_tick)

    def _on_tick(self, _widget, clock):
        now = clock.get_frame_time()
        if self._last_frame and now - self._last_frame < 1e6 / MAX_FRAMES_PER_SECOND:
            return GLib.SOURCE_CONTINUE

        seconds = (now - (self._last_frame or now)) / 1e6
        self._last_frame = now

        # meters rise immediately and fall slowly, like on a mixer
        previous = {index: self._lit_segments(index) for index in range(len(self.knobs))}
        for index in range(len(self.knobs)):
            level = self._levels[index] if self.active and index < len(self._levels) else 0
            shown = max(level, self._shown_levels.get(index, 0) - seconds * METER_FALL_PER_SECOND)
            self._shown_levels[index] = shown

            peak, hold = self._peaks.get(index, (0, 0))
            if shown >= peak:
                peak, hold = shown, PEAK_HOLD_SECONDS
            elif hold > 0:
                hold -= seconds
            else:
                peak = max(shown, peak - seconds * PEAK_FALL_PER_SECOND)
            self._peaks[index] = (peak, hold)

        highlighted = any(self._highlight_strength(index) > 0 for index in self._turned_at)
        if highlighted or self._was_highlighted or previous != {i: self._lit_segments(i) for i in previous}:
            self.queue_draw()
        self._was_highlighted = highlighted

        if highlighted or any(peak for peak, _hold in self._peaks.values()):
            return GLib.SOURCE_CONTINUE
        self._tick = 0
        return GLib.SOURCE_REMOVE

    _was_highlighted = False
    _box = None

    def _lit_segments(self, index):
        """How many segments are lit, and the number of the one that marks the peak."""
        peak, _hold = self._peaks.get(index, (0, 0))
        return math.ceil(self._shown_levels.get(index, 0) * METER_SEGMENTS), math.ceil(peak * METER_SEGMENTS)

    def _highlight_strength(self, index):
        turned_at = self._turned_at.get(index)
        if turned_at is None:
            return 0
        return max(0, 1 - (GLib.get_monotonic_time() - turned_at) / 1e6 / HIGHLIGHT_SECONDS)

    # input

    def _knob_at(self, x, y):
        scale, left, top = self._transform()
        for index, (cx, cy) in enumerate(self._centers()):
            dx, dy = (x - left) / scale - cx, (y - top) / scale - cy

            # includes the label below the knob
            if abs(dx) < 19 and -18 < dy < 31:
                return index
        return None

    def _on_click(self, _gesture, _count, x, y):
        self.grab_focus()
        index = self._knob_at(x, y)
        if index is not None:
            self.select(index)
            self.emit("knob-clicked", index)

    def _on_motion(self, _controller, x, y):
        self.set_cursor_from_name("default" if self._knob_at(x, y) is None else "pointer")

    def _on_key(self, _controller, key, _code, _state):
        step = {Gdk.KEY_Left: -1, Gdk.KEY_Right: 1}.get(key)
        if step is None:
            return False
        self.select(self.selected + step)
        return True

    # layout

    def do_get_request_mode(self):
        return Gtk.SizeRequestMode.CONSTANT_SIZE

    def do_measure(self, orientation, _for_size):
        size = WIDTH if orientation == Gtk.Orientation.HORIZONTAL else HEIGHT
        return int(size * 1.8), int(size * 3), -1, -1

    def _transform(self):
        full_width, full_height = WIDTH + 2 * MARGIN, HEIGHT + 2 * MARGIN
        scale = min(self.get_width() / full_width, self.get_height() / full_height)
        left = (self.get_width() - WIDTH * scale) / 2
        top = (self.get_height() - HEIGHT * scale) / 2
        return scale, left, top

    def _centers(self):
        return [(x * WIDTH, y * HEIGHT) for x, y in knob_positions(len(self.knobs))]

    # drawing

    def do_snapshot(self, snapshot):
        scale, left, top = self._transform()
        if scale <= 0:
            return

        snapshot.push_opacity(1 if self.active else 0.45)
        snapshot.translate(point(left, top))
        snapshot.scale(scale, scale)

        # everything that never changes is only drawn once
        if self._box is None:
            box = Gtk.Snapshot()
            self._draw_box(box)
            self._box = box.to_node()
        snapshot.append_node(self._box)

        for index, (knob, center) in enumerate(zip(self.knobs, self._centers())):
            self._draw_knob(snapshot, index, knob, *center)

        snapshot.pop()

    def _circle(self, snapshot, x, y, radius, fill):
        builder = Gsk.PathBuilder()
        builder.add_circle(point(x, y), radius)
        snapshot.append_fill(builder.to_path(), Gsk.FillRule.WINDING, fill)

    def _gradient_circle(self, snapshot, x, y, radius, inner, outer):
        """A circle that's lit from the top left."""
        clip = Gsk.RoundedRect()
        clip.init_from_rect(rect(x - radius, y - radius, 2 * radius, 2 * radius), radius)
        stops = [self._stop(0, inner), self._stop(1, outer)]
        snapshot.push_rounded_clip(clip)
        snapshot.append_radial_gradient(
            clip.bounds, point(x - radius * 0.35, y - radius * 0.45), radius * 1.4, radius * 1.4, 0, 1, stops
        )
        snapshot.pop()

    def _stop(self, offset, value):
        stop = Gsk.ColorStop()
        stop.offset = offset
        stop.color = value
        return stop

    def _draw_box(self, snapshot):
        outline = Gsk.RoundedRect()
        outline.init_from_rect(rect(0, 0, WIDTH, HEIGHT), 8)
        snapshot.append_outset_shadow(outline, color("black", 0.35), 0, 1.2, 0, 3.5)

        # the lid sits on a slightly visible lower part
        snapshot.push_rounded_clip(outline)
        snapshot.append_color(color("#a9a79d"), outline.bounds)
        snapshot.pop()

        lid = Gsk.RoundedRect()
        lid.init_from_rect(rect(1, 0.6, WIDTH - 2, HEIGHT - 3), 7.4)
        snapshot.push_rounded_clip(lid)
        stops = [self._stop(0, color("#d9d7cd")), self._stop(1, color("#c3c1b6"))]
        snapshot.append_linear_gradient(lid.bounds, point(0, 0), point(WIDTH * 0.6, HEIGHT), stops)
        snapshot.pop()
        snapshot.append_border(lid, [0.35] * 4, [color("#ecebe4")] * 4)

        for x in (9.5, WIDTH - 9.5):
            for y in (9, HEIGHT - 11):
                self._circle(snapshot, x, y, 4.6, color("#8f8d84"))
                self._circle(snapshot, x, y + 0.2, 4.1, color("#2c2c2a"))
                self._gradient_circle(snapshot, x, y + 0.2, 2.6, color("#8b8a86"), color("#4b4a47"))
                snapshot.save()
                snapshot.translate(point(x, y + 0.2))
                snapshot.rotate(35)
                for width, height in ((3.4, 0.6), (0.6, 3.4)):
                    snapshot.append_color(color("#262624"), rect(-width / 2, -height / 2, width, height))
                snapshot.restore()

    def _arc(self, x, y, radius, start, end):
        """An arc between two angles in degrees, clockwise from the top."""
        builder = Gsk.PathBuilder()
        steps = max(2, int(abs(end - start) / 3))
        for step in range(steps + 1):
            angle = math.radians(start + (end - start) * step / steps)
            position = (x + radius * math.sin(angle), y - radius * math.cos(angle))
            builder.line_to(*position) if step else builder.move_to(*position)
        return builder.to_path()

    def _draw_knob(self, snapshot, index, knob, x, y):
        accent = Adw.StyleManager.get_default().get_accent_color_rgba()
        fraction = (knob["raw"] or 0) / 1023
        angle = -SWEEP / 2 + SWEEP * fraction

        # selection, and a pulse for knobs that are being turned
        strength = self._highlight_strength(index)
        selected = index == self.selected and self.shows_selection
        if selected or strength:
            halo = accent.copy()
            halo.alpha = max(0.22 if selected else 0, 0.6 * strength)
            self._circle(snapshot, x, y, 20.8, halo)

        self._draw_meter(snapshot, index, x, y)

        stroke = Gsk.Stroke.new(1.6)
        stroke.set_line_cap(Gsk.LineCap.ROUND)
        snapshot.append_stroke(self._arc(x, y, 15.2, -SWEEP / 2, SWEEP / 2), stroke, color("black", 0.2))
        if self.active and fraction > 0.004:
            snapshot.append_stroke(self._arc(x, y, 15.2, -SWEEP / 2, angle), stroke, accent)

        actual = knob["actual"]
        if self.active and actual is not None and abs(actual - (knob["volume"] or 0)) > MIN_MARKED_DIFFERENCE:
            marker = math.radians(-SWEEP / 2 + SWEEP * min(1, actual))
            marker_x, marker_y = x + 15.2 * math.sin(marker), y - 15.2 * math.cos(marker)
            self._circle(snapshot, marker_x, marker_y, 2, accent)
            self._circle(snapshot, marker_x, marker_y, 1.2, color("white"))

        # the rings are about the position, but the knob itself is drawn like the real one was put on
        angle += knob["alignment"]

        # soft shadow to the lower right
        for offset, alpha in ((2.2, 0.08), (1.6, 0.1), (1.0, 0.14)):
            self._circle(snapshot, x + offset, y + offset * 1.2, 11.8, color("black", alpha))

        # wide base, ribbed body
        self._gradient_circle(snapshot, x, y, 11.8, color("#4a4c4c"), color("#131414"))
        self._circle(snapshot, x, y, 9.7, color("#0d0e0e"))
        self._gradient_circle(snapshot, x, y, 9.1, color("#3b3d3d"), color("#1a1b1b"))
        rib = Gsk.Stroke.new(0.7)
        for step in range(20):
            direction = math.radians(angle + step * 18 + 9)
            builder = Gsk.PathBuilder()
            builder.move_to(x + 7.6 * math.sin(direction), y - 7.6 * math.cos(direction))
            builder.line_to(x + 9.1 * math.sin(direction), y - 9.1 * math.cos(direction))
            snapshot.append_stroke(builder.to_path(), rib, color("#0a0b0b"))

        self._draw_cap(snapshot, x, y, angle, knob["color"] or DEFAULT_CAP_COLOR)

        volume = knob["volume"] if actual is None else actual
        if volume is not None and self.active:
            self._draw_text(snapshot, f"{round(volume * 100)}%", x, y + 17, 4.2, "#3d3c37", bold=True)
        self._draw_label(snapshot, knob["label"], x, y + 25.5, index)

    def _draw_meter(self, snapshot, index, x, y):
        lit, peak = self._lit_segments(index) if self.active else (0, 0)
        start = 0

        for limit, segment_color in METER_COLORS:
            end = min(lit, round(limit * METER_SEGMENTS))
            self._draw_segments(snapshot, x, y, start, end, color(segment_color))
            start = max(start, end)
        self._draw_segments(snapshot, x, y, lit, METER_SEGMENTS, color("black", 0.1))

        if peak > lit:
            peak_color = next(value for limit, value in METER_COLORS if peak <= round(limit * METER_SEGMENTS))
            self._draw_segments(snapshot, x, y, peak - 1, peak, color(peak_color))

    def _draw_segments(self, snapshot, x, y, start, end, segment_color):
        if start >= end:
            return

        if (start, end) not in self._segment_paths:
            step = SWEEP / METER_SEGMENTS
            builder = Gsk.PathBuilder()
            for segment in range(start, end):
                angle = -SWEEP / 2 + step * segment
                builder.add_path(self._arc(0, 0, 18.4, angle + step * 0.15, angle + step * 0.85))
            self._segment_paths[start, end] = builder.to_path()

        snapshot.save()
        snapshot.translate(point(x, y))
        snapshot.append_stroke(self._segment_paths[start, end], self._segment_stroke, segment_color)
        snapshot.restore()

    def _draw_cap(self, snapshot, x, y, angle, cap_color):
        """The colored top, which has the shape of a drop that points outwards."""
        snapshot.save()
        snapshot.translate(point(x, y))
        snapshot.rotate(angle)

        def drop(grow):
            radius = 5.9 + grow
            tip = -11 - grow

            # where tangents from the tip touch the circle
            half = math.acos(radius / -tip)
            builder = Gsk.PathBuilder()
            builder.move_to(0, tip)
            builder.line_to(radius * math.sin(half), -radius * math.cos(half))
            builder.svg_arc_to(radius, radius, 0, True, True, -radius * math.sin(half), -radius * math.cos(half))
            builder.close()
            return builder.to_path()

        snapshot.append_fill(drop(0.5), Gsk.FillRule.WINDING, color("black", 0.45))
        snapshot.append_fill(drop(0), Gsk.FillRule.WINDING, color(cap_color))
        snapshot.restore()

        # light always comes from the same direction, no matter where the knob points
        self._gradient_circle(snapshot, x, y, 5.3, color("white", 0.5), color("black", 0.07))

    def _draw_label(self, snapshot, text, x, y, index):
        """A piece of paper tape."""
        layout = self._layout(text.upper(), 4.6, bold=True)
        width = min(layout.get_pixel_size()[0] / 10, 40) + 5

        snapshot.save()
        snapshot.translate(point(x, y))
        snapshot.rotate((-1.6, 0.8, -0.5, -1.2, 1.4)[index % 5])
        paper = Gsk.RoundedRect()
        paper.init_from_rect(rect(-width / 2, -3.9, width, 7.8), 0.5)
        snapshot.append_outset_shadow(paper, color("black", 0.3), 0.1, 0.3, 0, 0.8)
        snapshot.append_color(color("#ece2c0"), paper.bounds)
        self._draw_text(snapshot, text.upper(), 0, 0, 4.6, "#33302a", bold=True)
        snapshot.restore()

    def _layout(self, text, size, bold=False):
        # text is laid out 10 times larger, since fonts get imprecise when they're tiny
        layout = self.create_pango_layout(text)
        font = self.get_pango_context().get_font_description().copy()
        font.set_absolute_size(size * 10 * Pango.SCALE)
        font.set_weight(Pango.Weight.BOLD if bold else Pango.Weight.NORMAL)
        layout.set_font_description(font)
        layout.set_ellipsize(Pango.EllipsizeMode.END)
        natural = layout.get_pixel_size()[0]
        layout.set_width(min(natural + 2, 400) * Pango.SCALE)
        return layout

    def _draw_text(self, snapshot, text, x, y, size, text_color, bold=False):
        layout = self._layout(text, size, bold)
        width, height = layout.get_pixel_size()
        snapshot.save()
        snapshot.translate(point(x - width / 20, y - height / 20))
        snapshot.scale(0.1, 0.1)
        snapshot.append_layout(layout, color(text_color))
        snapshot.restore()
