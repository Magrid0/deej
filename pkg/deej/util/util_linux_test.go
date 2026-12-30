package util

import (
	"bufio"
	"fmt"
	"io/ioutil"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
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

	groups, err := GetCurrentWindowNames()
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

	if len(groups) != 3 || len(groups[1]) == 0 ||
		!reflect.DeepEqual(groups[0], []string{"test-app"}) ||
		!reflect.DeepEqual(groups[2], []string{"Watch_Dogs 2"}) {
		t.Errorf("groups = %q, want app_id, process names and title", groups)
	}
}

func TestSteamWindowNames(t *testing.T) {
	command := exec.Command("sleep", "10")
	command.Env = []string{"PATH=/usr/bin", "SteamAppId=4247244285", "STEAM_COMPAT_APP_ID=4247244285", "SteamAppIdOther=1"}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer command.Wait()
	defer command.Process.Kill()

	// a process's environment can't be read until shortly after it starts
	names := SteamWindowNames(command.Process.Pid)
	for i := 0; i < 100 && len(names) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
		names = SteamWindowNames(command.Process.Pid)
	}

	if !reflect.DeepEqual(names, []string{"steam_app_4247244285"}) {
		t.Errorf("names = %q, want just the game's app_id", names)
	}

	if names := SteamWindowNames(0); len(names) != 0 {
		t.Errorf("names without a process = %q, want none", names)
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

func TestGetRecentWindowNamesFromNiri(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NIRI_SOCKET", dir+"/niri.sock")

	listener, err := net.Listen("unix", dir+"/niri.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		bufio.NewReader(conn).ReadString('\n')
		conn.Write([]byte(`{"Ok":{"Windows":[` +
			`{"id":1,"app_id":"old","title":"spotify","focus_timestamp":{"secs":5,"nanos":9}},` +
			`{"id":2,"app_id":"never","focus_timestamp":null},` +
			`{"id":3,"app_id":"newest","focus_timestamp":{"secs":7,"nanos":2}},` +
			`{"id":4,"app_id":"unknown"},` +
			`{"id":5,"app_id":"newer","focus_timestamp":{"secs":7,"nanos":1}}]}}` + "\n"))
	}()

	windows, err := GetRecentWindowNames()
	if err != nil {
		t.Fatal(err)
	}

	want := [][][]string{{{"newest"}, {}}, {{"newer"}, {}}, {{"old"}, {}}}
	if !reflect.DeepEqual(windows, want) {
		t.Errorf("got %q, want %q", windows, want)
	}
}
