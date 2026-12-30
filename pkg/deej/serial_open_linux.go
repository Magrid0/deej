package deej

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// linuxSerialPort hands exclusive access back before closing, so the port can
// be reopened even if another process still holds an older descriptor to it.
type linuxSerialPort struct {
	*os.File
}

func (p *linuxSerialPort) Close() error {
	if raw, err := p.File.SyscallConn(); err == nil {
		raw.Control(func(fd uintptr) {
			unix.IoctlSetInt(int(fd), unix.TIOCNXCL, 0)
		})
	}

	return p.File.Close()
}

// openSerialPort opens a serial device as raw 8N1 at the given baud rate.
//
// This is done by hand rather than through go-serial for two reasons:
//
//   - The port is claimed exclusively (TIOCEXCL). Wine/Proton probes serial
//     ports whenever a game starts, and since terminal settings are shared
//     between everyone who has the port open, that used to knock deej off its
//     own board several times in a row.
//   - The descriptor stays non-blocking, which lets Go's poller interrupt a
//     pending read when the port is closed. go-serial's reads can only end once
//     the board sends something.
func openSerialPort(path string, baudRate int) (io.ReadWriteCloser, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}

	if err := unix.IoctlSetInt(fd, unix.TIOCEXCL, 0); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("claim exclusive access to %s: %w", path, err)
	}

	settings := unix.Termios{
		Cflag:  unix.CLOCAL | unix.CREAD | unix.CS8 | unix.BOTHER,
		Ispeed: uint32(baudRate),
		Ospeed: uint32(baudRate),
	}
	settings.Cc[unix.VMIN] = 1

	if err := unix.IoctlSetTermios(fd, unix.TCSETS2, &settings); err != nil {
		unix.IoctlSetInt(fd, unix.TIOCNXCL, 0)
		unix.Close(fd)
		return nil, fmt.Errorf("configure %s: %w", path, err)
	}

	return &linuxSerialPort{os.NewFile(uintptr(fd), path)}, nil
}
