package util

import (
	"bufio"
	"fmt"
	"io/ioutil"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGetCurrentWindowNamesFromNiri(t *testing.T) {
	dir, err := ioutil.TempDir("", "deej-niri-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	socketPath := dir + "/niri.sock"

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen on fake niri socket: %v", err)
	}
	defer listener.Close()

	requestReceived := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			return
		}
		requestReceived <- strings.TrimSpace(line)

		response := fmt.Sprintf(`{"Ok":{"FocusedWindow":{"app_id":"test-app","pid":%d,"title":"Watch_Dogs 2"}}}`, os.Getpid())
		conn.Write([]byte(response + "\n"))
	}()

	oldSocket, hadSocket := os.LookupEnv("NIRI_SOCKET")
	if err := os.Setenv("NIRI_SOCKET", socketPath); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if hadSocket {
			os.Setenv("NIRI_SOCKET", oldSocket)
		} else {
			os.Unsetenv("NIRI_SOCKET")
		}
	}()

	names, titles, err := GetCurrentWindowNames()
	if err != nil {
		t.Fatalf("GetCurrentWindowNames: %v", err)
	}

	select {
	case request := <-requestReceived:
		if request != `"FocusedWindow"` {
			t.Errorf("unexpected niri request: %q", request)
		}
	default:
		t.Error("niri request was not received")
	}

	foundAppID := false
	for _, name := range names {
		if name == "test-app" {
			foundAppID = true
		}
	}
	if !foundAppID {
		t.Errorf("expected app_id in process names, got %v", names)
	}
	if len(titles) != 1 || titles[0] != "Watch_Dogs 2" {
		t.Errorf("titles = %v, want just the window title", titles)
	}
}

func TestConnectToNiriSkipsDeadSockets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("NIRI_SOCKET", filepath.Join(dir, "niri.wayland-1.100.sock"))

	if _, err := connectToNiri(); err == nil {
		t.Fatal("expected an error without any socket")
	}

	// a leftover that nothing listens on anymore
	if err := ioutil.WriteFile(filepath.Join(dir, "niri.wayland-1.200.sock"), nil, 0600); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("unix", filepath.Join(dir, "niri.wayland-1.300.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	conn, err := connectToNiri()
	if err != nil {
		t.Fatalf("expected to reach the working socket: %v", err)
	}
	conn.Close()
}

func TestProcessNamesReadsCurrentProcess(t *testing.T) {
	names := ProcessNames(os.Getpid())

	if len(names) == 0 {
		t.Fatal("expected at least one name for the current process")
	}

	for _, name := range names {
		if name == "" || strings.TrimSpace(name) != name {
			t.Fatalf("names = %#v, want no empty or untrimmed entries", names)
		}
	}
}
