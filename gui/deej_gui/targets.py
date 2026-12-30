"""Names and icons for what a slider can control."""

from gi.repository import Gio

# target: (name, short name for the label on the board, description, icon)
SPECIAL_TARGETS = {
    "master": ("Everything", "Master", "The volume of your current output", "audio-speakers-symbolic"),
    "deej.current": ("Focused window", "Current", "The app you're using, or the one before if it's silent", "focus-windows-symbolic"),
    "deej.unmapped": ("All other apps", "Others", "Apps that no knob controls", "view-more-symbolic"),
    "deej.brightness": ("Monitor brightness", "Brightness", "Your screen instead of a volume", "display-brightness-symbolic"),
    "mic": ("Microphone", "Mic", "Your current input", "audio-input-microphone-symbolic"),
}

BRIGHTNESS = "deej.brightness"

FALLBACK_ICON = "application-x-executable-symbolic"

_icons = None


def normalize(name):
    """Makes names comparable the same way deej does."""
    return "".join(c for c in name.lower() if c.isalnum())


def target_name(target, apps=()):
    special = SPECIAL_TARGETS.get(target.lower())
    if special:
        return special[0]

    # apps know how to write their own name
    for app in apps:
        if normalize(app["target"]) == normalize(target):
            return app["name"]

    name = target.removesuffix(".exe")
    return name.capitalize() if name.islower() else name


def slider_label(slider, index):
    """What's written on the board below a slider."""
    if slider["name"]:
        return slider["name"]
    if not slider["targets"]:
        return f"Knob {index + 1}"

    target = slider["targets"][0]
    special = SPECIAL_TARGETS.get(target.lower())
    return special[1] if special else target_name(target)


def target_icon(target):
    special = SPECIAL_TARGETS.get(target.lower())
    if special:
        return Gio.ThemedIcon.new(special[3])

    global _icons
    if _icons is None:
        _icons = {}
        for app in Gio.AppInfo.get_all():
            if not app.get_icon():
                continue
            names = [app.get_name(), (app.get_executable() or "").rsplit("/", 1)[-1]]
            if isinstance(app, Gio.DesktopAppInfo):
                names += [app.get_startup_wm_class() or "", (app.get_id() or "").removesuffix(".desktop").rsplit(".", 1)[-1]]
            for name in names:
                if normalize(name):
                    _icons.setdefault(normalize(name), app.get_icon())

    return _icons.get(normalize(target)) or Gio.ThemedIcon.new(FALLBACK_ICON)
