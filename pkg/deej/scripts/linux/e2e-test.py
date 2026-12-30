#!/usr/bin/env python3
"""End-to-end test for deej on Linux.

Runs a real deej binary against a private PipeWire instance (without access to
actual audio devices), a fake board on a pseudoterminal, and a fake niri. It
doesn't touch the user's audio, board, config or running deej, and takes about
20 seconds.

Usage: e2e-test.py [--keep] <deej binary> [deej arguments...]

Requires pipewire, wireplumber, pipewire-pulse, pactl and pacat.
"""

import json
import os
import pty
import shutil
import socket
import subprocess
import sys
import tempfile
import termios
import threading
import time
import tty

args = sys.argv[1:]
keep = "--keep" in args
args = [a for a in args if a != "--keep"]
if not args:
    sys.exit(__doc__)

DEEJ = [os.path.abspath(args[0])] + args[1:]

# keep this short, there's a limit of about 100 characters for socket paths
ROOT = tempfile.mkdtemp(prefix="deej-e2e-")
RUNTIME, CONFIG, DEEJ_DIR = (os.path.join(ROOT, d) for d in ("run", "config", "deej"))
WIREPLUMBER_CONFIG = os.path.join(CONFIG, "wireplumber/wireplumber.conf.d")
for path in (RUNTIME, DEEJ_DIR, WIREPLUMBER_CONFIG):
    os.makedirs(path, mode=0o700)

NO_BUS = f"unix:path={ROOT}/no-bus"
ENV = dict(
    os.environ,
    HOME=ROOT,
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


def run_niri(focused_window):
    listener = socket.socket(socket.AF_UNIX)
    listener.bind(f"{RUNTIME}/niri.wayland-1.1.sock")
    listener.listen()
    while True:
        connection, _ = listener.accept()
        connection.recv(100)
        connection.sendall((json.dumps({"Ok": {"FocusedWindow": focused_window}}) + "\n").encode())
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


def main():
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

    write_config(config)
    deej = start(*DEEJ, log="deej", cwd=DEEJ_DIR)
    time.sleep(1.5)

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
        ([0.39], [1.0], [0.3]),
    )
    board.send("512|205|717|512|307")

    client = Client("board", "config", "positions", "apps")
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

    # give it a different volume first, to see whether renaming a slider touches it
    window.update(app_id="firefox")
    board.send("512|205|819|512|307")
    check("renaming a slider", lambda: client.set(slider_names={"1": "Browser"}, slider_colors={"1": "#ff8800"}), "")
    check("client sees new names", lambda: client.latest["config"]["sliders"]["1"]["name"], "Browser")
    check("renaming doesn't touch volumes", lambda: app("firefox"), [0.8])
    check("assigning apps", lambda: client.set(slider_mapping={"3": ["discord", "other.exe"]}), "")
    check("assigned app gets its slider's volume", lambda: (app("other.exe"), app("firefox")), ([0.5], [0.2]))
    client.set(slider_mapping={"3": ["discord"]})
    time.sleep(0.5)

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


try:
    main()
finally:
    for process in reversed(processes):
        if process.poll() is None:
            process.kill()
    if keep or failures:
        print(f"Logs are in {ROOT}")
    else:
        shutil.rmtree(ROOT, ignore_errors=True)

sys.exit(1 if failures else 0)
