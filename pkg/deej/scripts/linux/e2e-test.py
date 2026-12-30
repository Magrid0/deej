#!/usr/bin/env python3
"""End-to-end test for deej on Linux.

Runs a real deej binary against a private PipeWire instance (without access to
actual audio devices), a fake board on a pseudoterminal, and a fake niri. It
doesn't touch the user's audio, board, config or running deej, and takes about
45 seconds. Both parts of it run at the same time, each with its own PipeWire.

Usage: e2e-test.py [--keep] [--volumes | --clients] <deej binary> [deej arguments...]

Requires pipewire, wireplumber, pipewire-pulse, pactl and pacat. Pausing an app is
only tested if mpv is installed.
"""

import json
import math
import os
import pty
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import termios
import threading
import time
import tty

args = sys.argv[1:]
keep = "--keep" in args
parts = [part for part in ("--volumes", "--clients") if part in args]
args = [a for a in args if a not in ("--keep", "--volumes", "--clients")]
if not args:
    sys.exit(__doc__)

if len(parts) != 1:
    running = [subprocess.Popen([sys.executable, __file__, part] + sys.argv[1:]) for part in ("--volumes", "--clients")]
    sys.exit(max([part.wait() for part in running]))

DEEJ = [os.path.abspath(args[0])] + args[1:]

# keep this short, there's a limit of about 100 characters for socket paths
ROOT = tempfile.mkdtemp(prefix="deej-e2e-")
RUNTIME, CONFIG, DEEJ_DIR = (os.path.join(ROOT, d) for d in ("run", "config", "deej"))
WIREPLUMBER_CONFIG = os.path.join(CONFIG, "wireplumber/wireplumber.conf.d")
for path in (RUNTIME, DEEJ_DIR, WIREPLUMBER_CONFIG):
    os.makedirs(path, mode=0o700)

NO_BUS = f"unix:path={ROOT}/no-bus"

# never touch the real monitor
BIN = f"{ROOT}/bin"
BRIGHTNESS = f"{ROOT}/brightness"
os.mkdir(BIN)
with open(BRIGHTNESS, "w") as f:
    f.write("25")
with open(f"{BIN}/ddcutil", "w") as f:
    f.write(f"""\
#!/bin/sh
sleep 0.1
case "$1" in
    detect) printf 'Invalid display\\n   I2C bus:          /dev/i2c-3\\n   DRM connector:    card1-%s\\n   Monitor:          ABC:Other Monitor:1\\n\\nDisplay 1\\n   I2C bus:          /dev/i2c-7\\n   Monitor:          ABC:Fake Monitor:123\\n' "${{OTHER_CONNECTOR:-HDMI-A-1}}" ;;
    getvcp) [ "$4" = 7 ] && echo "VCP 10 C $(cat {BRIGHTNESS}) 100" ;;
    setvcp) [ "$5" = 7 ] && echo "$3" > {BRIGHTNESS} ;;
esac
""")
os.chmod(f"{BIN}/ddcutil", 0o755)

ENV = dict(
    os.environ,
    HOME=ROOT,
    PATH=f"{BIN}:{os.environ['PATH']}",
    XDG_RUNTIME_DIR=RUNTIME,
    PIPEWIRE_RUNTIME_DIR=RUNTIME,
    PULSE_RUNTIME_PATH=f"{RUNTIME}/pulse",
    PULSE_SERVER=f"unix:{RUNTIME}/pulse/native",
    XDG_CONFIG_HOME=CONFIG,
    XDG_STATE_HOME=f"{ROOT}/state",
    DBUS_SESSION_BUS_ADDRESS=NO_BUS,
    DBUS_SYSTEM_BUS_ADDRESS=NO_BUS,
    DEEJ_NO_TRAY_ICON="1",
)
for name in ("NIRI_SOCKET", "WAYLAND_DISPLAY", "DISPLAY"):
    ENV.pop(name, None)

with open(f"{WIREPLUMBER_CONFIG}/no-hardware.conf", "w") as f:
    f.write(
        "wireplumber.profiles = { main = { hardware.audio = disabled, "
        "hardware.bluetooth = disabled, hardware.video-capture = disabled } }\n"
    )

processes = []
failures = 0


def start(*command, log, env={}, **kwargs):
    with open(f"{ROOT}/{log}.log", "a") as output:
        process = subprocess.Popen(command, env={**ENV, **env}, stdout=output, stderr=output, **kwargs)
    processes.append(process)
    return process


def pactl(*command):
    return subprocess.run(("pactl",) + command, env=ENV, capture_output=True, text=True, timeout=5).stdout


def volumes(kind, name_of):
    """Returns (name, volume) for every sink or sink input."""
    try:
        objects = json.loads(pactl("-f", "json", "list", kind))
    except json.JSONDecodeError:
        return []
    return [(name_of(o), round(next(iter(o["volume"].values()))["value"] / 65536, 2)) for o in objects]


def sink(name):
    return dict(volumes("sinks", lambda o: o["name"])).get(name)


def app(name):
    """Returns the volumes of an app's streams."""
    streams = volumes("sink-inputs", lambda o: o["properties"].get("application.name"))
    return [volume for app_name, volume in streams if app_name == name]


def play(name, binary=None, env={}):
    properties = [f"--property=application.name={name}", f"--property=application.process.binary={binary or name}"]
    return start("pacat", "--playback", "--raw", *properties, "/dev/zero", log="pacat", env=env)


def play_tone(name, pulsing=False):
    path = f"{ROOT}/pulsing-tone" if pulsing else f"{ROOT}/tone"
    with open(path, "wb") as f:
        for i in range(44100 * (30 if pulsing else 10)):
            amplitude = 0 if pulsing and i // 4410 % 2 else 16000
            f.write(struct.pack("<hh", *[int(amplitude * math.sin(i / 16))] * 2))
    return start("pacat", "--playback", "--raw", f"--property=application.name={name}", path, log="pacat")


class PausablePlayer:
    """Plays the last tone with mpv, since pacat can't pause."""

    def __init__(self, name):
        self.path = f"{ROOT}/mpv.sock"
        raw = ["--demuxer=rawaudio", "--demuxer-rawaudio-rate=44100", "--demuxer-rawaudio-format=s16le"]
        output = ["--ao=pulse", f"--audio-client-name={name}", f"--input-ipc-server={self.path}"]
        self.process = start("mpv", "--no-config", "--no-terminal", "--loop", *output, *raw, f"{ROOT}/tone", log="mpv")

    def pause(self, paused):
        with socket.socket(socket.AF_UNIX) as connection:
            connection.connect(self.path)
            connection.sendall((json.dumps({"command": ["set_property", "pause", paused]}) + "\n").encode())
            connection.recv(200)


def recordings():
    return len(pactl("list", "short", "source-outputs").splitlines())


def brightness():
    with open(BRIGHTNESS) as f:
        return int(f.read() or -1)


def add_sink(name):
    pactl("load-module", "module-null-sink", f"sink_name={name}")


def check(title, get, want, timeout=4):
    """Waits for get() to return the wanted value, and to keep doing so."""
    global failures
    deadline = time.time() + timeout
    while (got := get()) != want and time.time() < deadline:
        time.sleep(0.1)
    if got == want:
        time.sleep(0.3)
        got = get()
    failures += got != want
    print(f"{'PASS' if got == want else 'FAIL'}  {title}" + ("" if got == want else f": got {got}, want {want}"), flush=True)


class Client:
    """Talks to deej like its window and widget do."""

    def __init__(self, *topics):
        self.latest = {}
        self.received = 0
        self.results = {}
        self.socket = socket.socket(socket.AF_UNIX)
        self.socket.connect(f"{RUNTIME}/deej.sock")
        threading.Thread(target=self.run, daemon=True).start()
        self.send(type="watch", topics=topics)

    def run(self):
        for line in self.socket.makefile():
            message = json.loads(line)
            if message["type"] == "result":
                self.results[message["id"]] = message["error"]
            else:
                self.latest[message["type"]] = message
                self.received += 1

    def send(self, **message):
        self.socket.sendall((json.dumps(message) + "\n").encode())

    def set(self, **settings):
        request = len(self.results) + 100
        self.send(type="set", id=request, settings=settings)
        for _ in range(20):
            if request in self.results:
                return self.results[request]
            time.sleep(0.1)
        return "no answer"

    def apps(self):
        return {app["name"]: (app["target"], round(app["volume"], 2)) for app in self.latest["apps"]["apps"]}

    def target(self, name):
        apps = self.latest["apps"]["targets"].get(name, [])
        return [(app["name"], round(app["volume"], 2)) for app in apps]


class Board:
    def __init__(self):
        self.line = "512|512|512|512|512"
        self.controller, terminal = pty.openpty()
        tty.setraw(terminal)
        self.path = os.ttyname(terminal)
        threading.Thread(target=self.run, daemon=True).start()

    def run(self):
        while True:
            os.write(self.controller, f"{self.line}\r\n".encode())
            time.sleep(0.03)

    def send(self, line):
        self.line = line
        time.sleep(0.5)


# further windows, with a focus_timestamp
older_windows = []


def run_niri(focused_window):
    listener = socket.socket(socket.AF_UNIX)
    listener.bind(f"{RUNTIME}/niri.wayland-1.1.sock")
    listener.listen()
    while True:
        connection, _ = listener.accept()
        request = json.loads(connection.recv(100))
        reply = {
            # popups take the focus away without being windows
            "FocusedWindow": None if focused_window.get("popup") else {"id": 5, **focused_window},
            "Workspaces": [
                {"id": 1, "is_focused": False, "active_window_id": 4},
                {"id": 2, "is_focused": True, "active_window_id": 5},
            ],
            "Windows": [{"id": 4, "app_id": "firefox", "pid": None, "title": ""}, {"id": 5, **focused_window}, *older_windows],
        }[request]
        connection.sendall((json.dumps({"Ok": {request: reply}}) + "\n").encode())
        connection.close()


def write_config(text):
    # replace the file like many editors do
    with open(f"{DEEJ_DIR}/new", "w") as f:
        f.write(text)
    os.rename(f"{DEEJ_DIR}/new", f"{DEEJ_DIR}/config.yaml")


def connections_lost():
    with open(f"{ROOT}/deej.log") as f:
        return f.read().count("connection lost")


def probe_port(path):
    """Does what makes a tty unusable for others: change its settings."""
    try:
        fd = os.open(path, os.O_RDWR | os.O_NOCTTY | os.O_NONBLOCK)
    except OSError:
        return
    settings = termios.tcgetattr(fd)
    settings[6][termios.VMIN] = settings[6][termios.VTIME] = 0
    termios.tcsetattr(fd, termios.TCSANOW, settings)
    os.close(fd)


def start_servers():
    """Returns the board, the config, the focused window and the audio server."""
    board = Board()
    config = f"""\
slider_mapping:
  0: master
  1: firefox
  2: deej.current
  3: discord
  4: [spotify, tauon]
com_port: {board.path}
noise_reduction: low
"""
    window = {"app_id": "mygame", "pid": None, "title": "spotify"}
    threading.Thread(target=run_niri, args=(window,), daemon=True).start()

    start("pipewire", log="pipewire")
    time.sleep(0.5)
    start("wireplumber", log="wireplumber")
    pulse = start("pipewire-pulse", log="pulse")
    time.sleep(1.5)
    return board, config, window, pulse


def test_volumes():
    board, config, window, pulse = start_servers()

    earlier = play("tauon")
    time.sleep(0.5)
    write_config(config)
    deej = start(*DEEJ, log="deej", cwd=DEEJ_DIR)
    time.sleep(3)
    check("app that was playing before gets its slider's volume", lambda: app("tauon"), [0.5])
    pactl("set-sink-input-volume", pactl("list", "short", "sink-inputs").split()[0], "90%")
    other = play("other")
    time.sleep(1)
    check("its volume can be changed elsewhere", lambda: app("tauon"), [0.9])
    for process in (earlier, other):
        process.kill()
        process.wait()

    add_sink("A")
    check("master is applied when an output appears after startup", lambda: sink("A"), 0.5)

    board.send("512|205|512|512|512")
    firefox = play("firefox")
    check("slider moved while its app was silent", lambda: app("firefox"), [0.2])

    spotify = play("spotify")
    time.sleep(0.5)
    board.send("512|205|512|512|307")
    tauon = play("tauon")
    check("group member that starts later", lambda: (app("spotify"), app("tauon")), ([0.3], [0.3]))

    # after deej has stopped checking on it
    time.sleep(2.2)
    streams = json.loads(pactl("-f", "json", "list", "sink-inputs"))
    index = next(s["index"] for s in streams if s["properties"].get("application.name") == "firefox")
    pactl("set-sink-input-volume", str(index), "90%")
    ping = play("firefox ping", "firefox")
    check("another stream of the same app gets its volume", lambda: app("firefox ping"), [0.2])
    time.sleep(2.2)
    check("existing streams keep theirs", lambda: app("firefox"), [0.9])
    ping.kill()
    ping.wait()
    board.send("512|307|512|512|307")
    board.send("512|205|512|512|307")

    board.send("512|9999|512|512|307")
    check("corrupted value is ignored", lambda: app("firefox"), [0.2])
    board.send("512|205|512|512|307")

    for _ in range(3):
        probe_port(board.path)
        time.sleep(0.3)
    check("other programs can't disturb the serial connection", connections_lost, 0)

    write_config(config.replace("1: firefox", "1: discord").replace("3: discord", "3: firefox"))
    check("replaced config file is reloaded", lambda: app("firefox"), [0.5])
    write_config(config)
    time.sleep(1)

    game = play("mygame")
    time.sleep(0.8)
    write_config(config.replace("noise_reduction: low", "noise_reduction: low\ninvert_sliders: false\nbaud_rate: 19200"))
    time.sleep(1)
    check("deej.current is left alone unless its slider moves", lambda: app("mygame"), [1.0])
    board.send("512|205|717|512|307")
    check("deej.current doesn't jump", lambda: (app("mygame"), app("spotify")), ([1.0], [0.3]))
    board.send("512|205|359|512|307")
    check("deej.current goes down gradually", lambda: app("mygame"), [0.5])
    board.send("512|205|0|512|307")
    board.send("512|205|717|512|307")
    check("deej.current prefers app names over titles", lambda: (app("mygame"), app("spotify")), ([0.7], [0.3]))

    # what Proton games look like, next to another Wine program
    window.update(app_id="steam_app_42", title="My Game™ – DX12")
    proton = play("MyGame-Win64-Shipping.exe", "wine64-preloader", {"SteamAppId": "42"})
    wine = play("other.exe", "wine64-preloader")
    time.sleep(0.8)
    board.send("512|205|409|512|307")
    check(
        "deej.current finds Proton games",
        lambda: (app("MyGame-Win64-Shipping.exe"), app("other.exe"), app("spotify")),
        ([0.56], [1.0], [0.3]),
    )
    board.send("512|205|0|512|307")
    board.send("512|205|717|512|307")

    board.send("307|205|717")
    check("board with fewer sliders than the config", lambda: sink("A"), 0.3)
    board.send("512|205|717|512|307")

    for process in (firefox, spotify, tauon, game, proton, wine, pulse):
        process.terminate()
        process.wait()
    time.sleep(1)
    pulse = start("pipewire-pulse", log="pulse")
    time.sleep(1.5)
    if sink("A") is None:
        add_sink("A")
    time.sleep(0.5)
    board.send("819|205|717|512|307")
    check("audio server restart", lambda: sink("A"), 0.8)

    # let the volume of the sink above settle, since "master" is about to be a different one
    time.sleep(2.2)
    add_sink("B")
    pactl("set-default-sink", "B")
    time.sleep(0.5)
    board.send("614|205|717|512|307")
    check("master follows the default output", lambda: (sink("A"), sink("B")), (0.8, 0.6))

    deej.terminate()
    check("clean exit", deej.poll, 0)


def test_clients():
    board, config, window, _ = start_servers()
    write_config(config)
    deej = start(*DEEJ, log="deej", cwd=DEEJ_DIR)
    add_sink("A")
    board.line = "512|205|0|512|307"
    firefox, spotify, tauon, game = (play(name) for name in ("firefox", "spotify", "tauon", "mygame"))
    proton = play("MyGame-Win64-Shipping.exe", "wine64-preloader", {"SteamAppId": "42"})
    play("other.exe", "wine64-preloader")
    time.sleep(2)

    # both games to 70%
    board.send("512|205|717|512|307")
    board.send("512|205|0|512|307")
    board.send("512|205|717|512|307")
    window.update(app_id="steam_app_42", title="My Game™ – DX12")
    board.send("512|205|0|512|307")
    board.send("512|205|717|512|307")

    client = Client("board", "config", "positions", "apps", "dimming")
    time.sleep(0.5)
    check("client sees the board", lambda: (client.latest["board"]["connected"], client.latest["board"]["port"]), (True, board.path))
    check("client sees live positions", lambda: client.latest["positions"]["raw"], [512, 205, 717, 512, 307])
    check(
        "client sees apps",
        client.apps,
        {
            "firefox": ("firefox", 0.2),
            "mygame": ("mygame", 0.7),
            "MyGame-Win64-Shipping": ("MyGame-Win64-Shipping.exe", 0.7),
            "other": ("other.exe", 1.0),
            "spotify": ("spotify", 0.3),
            "tauon": ("tauon", 0.3),
        },
    )
    check(
        "client sees what targets refer to",
        lambda: [client.target(t) for t in ("master", "discord", "deej.current")],
        [[("master", 0.5)], [], [("MyGame-Win64-Shipping", 0.7)]],
    )
    check("invalid settings are refused", lambda: client.set(slider_colors={"1": "red"}), 'invalid color "red"')

    check("client sees the focused app", lambda: [a["name"] for a in client.latest["apps"]["focused"]], ["MyGame-Win64-Shipping"])
    window["popup"] = True
    time.sleep(0.5)
    check("popups don't hide the focused app", lambda: [a["name"] for a in client.latest["apps"]["focused"]], ["MyGame-Win64-Shipping"])
    window["popup"] = False

    # everything so far is just playing silence
    levels = Client("levels")

    def current_levels():
        return levels.latest["levels"]["levels"]

    time.sleep(1)
    check("silence has no level", current_levels, [0, 0, 0, 0, 0])
    tone = play_tone("firefox")
    board.send("1023|1023|0|512|307")
    check("sound has a level", lambda: [level > 0.8 for level in current_levels()], [True, True, False, False, False])
    board.send("1023|307|0|512|307")
    time.sleep(1)
    check("levels go down with the volume", lambda: [0.3 < level < 0.5 for level in current_levels()], [True, True, False, False, False])
    board.send("1023|0|0|512|307")
    check("no level at a volume of 0", current_levels, [0, 0, 0, 0, 0])
    check("meters are recording", lambda: recordings() > 0, True)
    if shutil.which("mpv"):
        board.send("1023|1023|0|1023|307")
        player = PausablePlayer("discord")

        # levels are only sent if they change
        pulsing_tone = play_tone("firefox", pulsing=True)
        check("another app has a level", lambda: current_levels()[3] > 0.8, True)
        player.pause(True)
        check("paused app has no level", lambda: current_levels()[3], 0)
        time.sleep(1.5)
        before, count = recordings(), levels.received
        time.sleep(2)
        check("paused app doesn't slow down the others", lambda: levels.received - count > 25, True)
        check("recordings don't pile up", lambda: recordings() <= before, True)
        player.pause(False)
        check("resumed app has a level", lambda: current_levels()[3] > 0.8, True)

        # it's paused before anyone starts watching now
        player.pause(True)
        levels.send(type="watch", topics=[])
        check("meters stop while nobody's interested", recordings, 0)
        levels.send(type="watch", topics=["levels"])
        time.sleep(1.5)
        count = levels.received
        time.sleep(2)
        check("app that was paused already doesn't slow down the others", lambda: levels.received - count > 25, True)
        player.process.kill()
        player.process.wait()
        pulsing_tone.kill()
        pulsing_tone.wait()
        board.send("1023|0|0|512|307")
    else:
        print("SKIP  pausing apps, needs mpv")

    levels.socket.shutdown(socket.SHUT_RDWR)
    check("meters stop when nobody watches", recordings, 0)
    tone.kill()
    tone.wait()
    board.send("512|205|717|512|307")

    # give it a different volume first, to see whether renaming a slider touches it
    window.update(app_id="firefox")
    board.send("512|205|819|512|307")
    check("deej.current leaves apps with their own slider alone", lambda: app("firefox"), [0.2])
    check("client still sees the focused app", lambda: ([a["name"] for a in client.latest["apps"]["focused"]], client.target("deej.current")), (["firefox"], []))
    older_windows[:] = [
        {"id": 10, "app_id": "steam_app_42", "pid": None, "title": "", "focus_timestamp": {"secs": 50, "nanos": 1}},
        {"id": 11, "app_id": "mygame", "pid": None, "title": "", "focus_timestamp": {"secs": 50, "nanos": 2}},
        {"id": 12, "app_id": "terminal", "pid": None, "title": "other.exe", "focus_timestamp": {"secs": 60, "nanos": 0}},
    ]
    check("deej.current stays with the app from before", lambda: client.target("deej.current"), [("mygame", 0.7)])
    board.send("512|205|409|512|307")
    check("deej.current still controls that app", lambda: (app("mygame"), app("firefox")), ([0.34], [0.2]))
    window.update(app_id="terminal", title="~")
    board.send("512|205|614|512|307")
    check("deej.current controls it from a silent window", lambda: (app("mygame"), app("other.exe")), ([0.57], [1.0]))
    game.kill()
    game.wait()
    check("deej.current goes on to the window before that", lambda: client.target("deej.current"), [("MyGame-Win64-Shipping", 0.7)])
    recent = lambda: [a["name"] for a in client.latest["apps"]["recent"]]
    check("client sees recent apps", lambda: ("mygame" in recent(), "firefox" in recent()), (True, False))
    older_windows.clear()
    window.update(app_id="firefox")
    board.send("512|205|819|512|307")
    time.sleep(2.2)
    streams = json.loads(pactl("-f", "json", "list", "sink-inputs"))
    index = next(s["index"] for s in streams if s["properties"].get("application.name") == "firefox")
    pactl("set-sink-input-volume", str(index), "60%")
    check("renaming a slider", lambda: client.set(slider_names={"1": "Browser"}, slider_colors={"1": "#ff8800"}, slider_alignment={"1": -12}), "")
    check("client sees the alignment", lambda: client.latest["config"]["sliders"]["1"]["alignment"], -12)
    check("client sees new names", lambda: client.latest["config"]["sliders"]["1"]["name"], "Browser")
    check("renaming doesn't touch volumes", lambda: app("firefox"), [0.6])
    check("assigning apps", lambda: client.set(slider_mapping={"3": ["discord", "other.exe"]}), "")
    check("assigned app gets its slider's volume", lambda: (app("other.exe"), app("firefox")), ([0.5], [0.2]))
    client.set(slider_mapping={"3": ["deej.brightness"]})
    check("client sees the brightness", lambda: client.target("deej.brightness"), [("Fake Monitor", 0.25)])
    board.send("512|205|819|256|307")
    check("brightness goes down gradually", brightness, 13)
    for value in range(256, 1024, 64):
        board.line = f"512|205|819|{value}|307"
        time.sleep(0.03)
    board.send("512|205|819|1023|307")
    check("brightness reaches the end", brightness, 100)

    other = {"name": "Other Monitor", "connector": "HDMI-A-1"}
    dimming = lambda: (client.latest["dimming"]["monitors"], client.latest["dimming"]["brightness"])
    check("other monitors are left alone by default", dimming, ([], 0))
    check("dimming other monitors", lambda: client.set(dim_other_monitors=True), "")
    check("client gets the other monitor", dimming, ([other], 1))
    board.send("512|205|819|0|307")
    check("dimming follows the brightness", dimming, ([other], 0))
    check("not dimming other monitors", lambda: client.set(dim_other_monitors=False), "")
    check("dimming stops", dimming, ([], 0))
    client.set(dim_other_monitors=True)

    with open(BRIGHTNESS, "w") as f:
        f.write("40")
    client.set(slider_mapping={"3": ["discord"]})
    time.sleep(0.5)
    board.send("512|205|819|512|307")
    check("reassigned slider leaves the brightness alone", brightness, 40)

    deej.terminate()
    deej.wait()
    start(*DEEJ, log="deej", cwd=DEEJ_DIR)
    time.sleep(1)
    client = Client("apps", "dimming")
    time.sleep(0.5)
    check("dimming continues after a restart", dimming, ([other], 0.4))
    check("recent apps survive a restart", lambda: "mygame" in recent(), True)


try:
    test_volumes() if parts == ["--volumes"] else test_clients()
finally:
    for process in reversed(processes):
        if process.poll() is None:
            process.kill()
    if keep or failures:
        print(f"Logs are in {ROOT}")
    else:
        shutil.rmtree(ROOT, ignore_errors=True)

sys.exit(1 if failures else 0)
