package deej

import (
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// opens a pseudoterminal, returning its controlling end and the path of the other one
func openTestTerminal(t *testing.T) (*os.File, string) {
	controller, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("can't open a pseudoterminal: %v", err)
	}
	t.Cleanup(func() { controller.Close() })

	number, err := unix.IoctlGetInt(int(controller.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Skipf("can't get pseudoterminal number: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(controller.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Skipf("can't unlock pseudoterminal: %v", err)
	}

	return controller, "/dev/pts/" + strconv.Itoa(number)
}

func TestOpenSerialPortIsExclusiveUntilClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can always open the port")
	}

	_, path := openTestTerminal(t)

	port, err := openSerialPort(path, 9600)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY, 0); !errors.Is(err, unix.EBUSY) {
		t.Errorf("opening the port again: got %v, want EBUSY", err)
	}

	port.Close()

	port, err = openSerialPort(path, 9600)
	if err != nil {
		t.Fatalf("reopen after closing: %v", err)
	}
	port.Close()
}

func TestClosingSerialPortInterruptsRead(t *testing.T) {
	_, path := openTestTerminal(t)

	port, err := openSerialPort(path, 9600)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := port.Read(make([]byte, 1))
		done <- err
	}()

	time.Sleep(50 * time.Millisecond)
	port.Close()

	select {
	case err := <-done:
		if err == nil {
			t.Error("expected the read to fail")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read is still blocked after closing the port")
	}
}
