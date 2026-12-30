# Arch Linux package

This directory builds `deej-git`, a pacman-managed build of the Linux fork.

## Build and install

```sh
cd packaging/arch
makepkg -si
```

`makepkg -si` asks for your sudo password to install the package.

The PKGBUILD builds from this local checkout (`../..`), not from GitHub.
Commit your changes first; `makepkg` packages the current HEAD. Use
`makepkg -sif` to force a rebuild after committing.

Then enable the user service once:

```sh
systemctl --user daemon-reload
systemctl --user enable --now deej.service
```

The service starts and stops with the systemd user manager, independently of the
graphical session. deej waits for the board, and reconnects to the audio server
if that restarts. If there's no audio server at all on startup, systemd keeps
restarting deej until there is.

## Configuration

On first start, `/usr/bin/deej` creates:

```text
~/.config/deej/config.yaml
```

The easiest way to change settings is the `deej` app (`deej-gui`), which needs
`gtk4`, `libadwaita` and `python-gobject`.

The default config is installed at `/usr/share/deej/config.yaml`. Edit the file
in your home directory; it will not be overwritten on upgrades.

The package installs:

- `/usr/bin/deej` - launcher that uses `~/.config/deej`
- `/usr/lib/deej/deej` - the actual binary
- `/usr/lib/systemd/user/deej.service` - systemd user service
- `/usr/share/deej/config.yaml` - default config template
- `/usr/bin/deej-gui`, `/usr/lib/deej/gui` - settings window
- `/etc/xdg/quickshell/dms-plugins/deej` - DankMaterialShell widget

## Useful commands

```sh
systemctl --user status deej.service
systemctl --user restart deej.service
journalctl --user -u deej.service -f
/usr/bin/deej --verbose   # debug logs (stop the service first)
pacman -Q deej-git
pacman -Rns deej-git
```
