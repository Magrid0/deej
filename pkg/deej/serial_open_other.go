//go:build !linux
// +build !linux

package deej

import (
	"io"

	"github.com/jacobsa/go-serial/serial"
)

func openSerialPort(path string, baudRate int) (io.ReadWriteCloser, error) {
	return serial.Open(serial.OpenOptions{
		PortName: path,
		BaudRate: uint(baudRate),
		DataBits: 8,
		StopBits: 1,

		// a minimum read size of 0 prevents a rare bug on windows where serial
		// reads get congested, resulting in significant lag
		MinimumReadSize: 0,
	})
}
