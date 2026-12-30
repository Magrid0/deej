package util

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const niriRequestTimeout = 500 * time.Millisecond

type niriFocusedWindow struct {
	AppID string `json:"app_id"`
	PID   *int   `json:"pid"`
	Title string `json:"title"`
}

type niriReply struct {
	Ok *struct {
		FocusedWindow *niriFocusedWindow `json:"FocusedWindow"`
	} `json:"Ok"`
	Err *string `json:"Err"`
}

// getCurrentWindowNames queries niri's IPC for the focused window. The process
// names are the process's comm, its executable's basename, and the window's
// app_id. For XWayland apps niri may report xwayland-satellite as the PID, so
// the title can be the only link to a game's audio stream.
func getCurrentWindowNames() ([]string, []string, error) {
	window, err := getNiriFocusedWindow()
	if err != nil {
		return nil, nil, err
	}

	if window == nil {
		return nil, nil, nil
	}

	names := []string{}

	if window.PID != nil {
		names = append(names, ProcessNames(*window.PID)...)
	}

	names = append(names, window.AppID)

	return uniqueNonEmpty(names), uniqueNonEmpty([]string{window.Title}), nil
}

// ProcessNames returns the names a running process goes by: its comm (which is
// cut off after 15 characters) and the basename of its executable
func ProcessNames(pid int) []string {
	if pid <= 0 {
		return nil
	}

	names := []string{}

	if data, err := ioutil.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); err == nil {
		names = append(names, string(data))
	}

	if executable, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {

		// this happens to running apps when they're updated
		executable = strings.TrimSuffix(executable, " (deleted)")
		names = append(names, filepath.Base(executable))
	}

	return uniqueNonEmpty(names)
}

func getNiriFocusedWindow() (*niriFocusedWindow, error) {
	conn, err := connectToNiri()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(niriRequestTimeout)); err != nil {
		return nil, fmt.Errorf("set niri IPC deadline: %w", err)
	}

	if _, err := conn.Write([]byte("\"FocusedWindow\"\n")); err != nil {
		return nil, fmt.Errorf("write niri IPC request: %w", err)
	}

	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("read niri IPC reply: %w", err)
	}

	var reply niriReply
	if err := json.Unmarshal(line, &reply); err != nil {
		return nil, fmt.Errorf("parse niri IPC reply: %w", err)
	}

	if reply.Err != nil {
		return nil, fmt.Errorf("niri IPC error: %s", *reply.Err)
	}

	if reply.Ok == nil {
		return nil, fmt.Errorf("unexpected niri IPC reply: %s", strings.TrimSpace(string(line)))
	}

	return reply.Ok.FocusedWindow, nil
}

// connectToNiri connects to the first niri socket that works. $NIRI_SOCKET can't
// be fully relied on: as a service, deej may start before niri (so it's not set)
// or outlive it (so it belongs to a previous session)
func connectToNiri() (net.Conn, error) {
	socketPaths := []string{}

	if socketPath := os.Getenv("NIRI_SOCKET"); socketPath != "" {
		socketPaths = append(socketPaths, socketPath)
	}

	socketPaths = append(socketPaths, findNiriSockets()...)

	if len(socketPaths) == 0 {
		return nil, fmt.Errorf("NIRI_SOCKET is not set and no niri socket was found")
	}

	var lastError error

	for _, socketPath := range socketPaths {
		conn, err := net.DialTimeout("unix", socketPath, niriRequestTimeout)
		if err == nil {
			return conn, nil
		}

		lastError = err
	}

	return nil, fmt.Errorf("connect to niri IPC: %w", lastError)
}

// findNiriSockets returns niri's sockets for this user, newest first. A crashed
// niri can leave its socket behind
func findNiriSockets() []string {
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		return nil
	}

	matches, err := filepath.Glob(filepath.Join(runtimeDir, "niri.*.sock"))
	if err != nil {
		return nil
	}

	modTime := func(path string) time.Time {
		info, err := os.Stat(path)
		if err != nil {
			return time.Time{}
		}

		return info.ModTime()
	}

	sort.Slice(matches, func(i, j int) bool {
		return modTime(matches[i]).After(modTime(matches[j]))
	})

	return matches
}

func uniqueNonEmpty(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))

	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}

		if _, exists := seen[value]; exists {
			continue
		}

		seen[value] = struct{}{}
		result = append(result, value)
	}

	return result
}
