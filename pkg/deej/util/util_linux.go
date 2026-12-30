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

type niriWindow struct {
	ID    uint64 `json:"id"`
	AppID string `json:"app_id"`
	PID   *int   `json:"pid"`
	Title string `json:"title"`

	// missing in older versions of niri, and if it was never focused
	FocusTimestamp *niriTimestamp `json:"focus_timestamp"`
}

// niriTimestamp is how long the system had been running
type niriTimestamp struct {
	Seconds     uint64 `json:"secs"`
	Nanoseconds uint32 `json:"nanos"`
}

type niriWorkspace struct {
	IsFocused      bool    `json:"is_focused"`
	ActiveWindowID *uint64 `json:"active_window_id"`
}

type niriReply struct {
	Ok  map[string]json.RawMessage `json:"Ok"`
	Err *string                    `json:"Err"`
}

// getCurrentWindowNames queries niri's IPC for the focused window. Its app_id
// comes first: process names can be shared by unrelated apps (such as electron or
// wine64-preloader), and for XWayland apps niri may report xwayland-satellite as
// the PID. Titles can say anything, including the name of another app.
func getCurrentWindowNames() ([][]string, error) {
	window, err := getNiriFocusedWindow()
	if err != nil {
		return nil, err
	}

	if window == nil {
		return nil, nil
	}

	processNames := []string{}
	if window.PID != nil {
		processNames = ProcessNames(*window.PID)
	}

	return [][]string{
		uniqueNonEmpty([]string{window.AppID}),
		processNames,
		uniqueNonEmpty([]string{window.Title}),
	}, nil
}

// getRecentWindowNames asks niri when each window was focused, so there's no need
// to keep track of that. Titles are left out: they can say anything, and it's much
// more likely that one of many windows mentions another app than that the focused
// one does.
func getRecentWindowNames() ([][][]string, error) {
	var windows []niriWindow
	if err := niriRequest("Windows", &windows); err != nil {
		return nil, err
	}

	names := [][][]string{}
	for _, window := range sortByFocus(windows) {
		processNames := []string{}
		if window.PID != nil {
			processNames = ProcessNames(*window.PID)
		}

		names = append(names, [][]string{uniqueNonEmpty([]string{window.AppID}), processNames})
	}

	return names, nil
}

// sortByFocus returns all windows that have been focused, latest first
func sortByFocus(windows []niriWindow) []niriWindow {
	focused := []niriWindow{}
	for _, window := range windows {
		if window.FocusTimestamp != nil {
			focused = append(focused, window)
		}
	}

	sort.SliceStable(focused, func(i, j int) bool {
		a, b := focused[i].FocusTimestamp, focused[j].FocusTimestamp
		if a.Seconds != b.Seconds {
			return a.Seconds > b.Seconds
		}

		return a.Nanoseconds > b.Nanoseconds
	})

	return focused
}

// SteamWindowNames returns the app_id that Proton gives to the windows of a
// process, if it was started by Steam (or something compatible, like umu). It's
// often the only thing that windows and audio streams of a game have in common:
// the former don't say which executable they belong to.
func SteamWindowNames(pid int) []string {
	if pid <= 0 {
		return nil
	}

	environment, err := ioutil.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return nil
	}

	names := []string{}

	for _, variable := range strings.Split(string(environment), "\x00") {
		for _, prefix := range []string{"SteamAppId=", "STEAM_COMPAT_APP_ID="} {
			if appID := strings.TrimPrefix(variable, prefix); appID != variable && appID != "" {
				names = append(names, "steam_app_"+appID)
			}
		}
	}

	return uniqueNonEmpty(names)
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

// getNiriFocusedWindow returns nil if there's no window
func getNiriFocusedWindow() (*niriWindow, error) {
	var focused *niriWindow
	if err := niriRequest("FocusedWindow", &focused); err != nil || focused != nil {
		return focused, err
	}

	// launchers, the popups of bars etc. take the focus without being windows. the
	// window that's going to get it back is the one that users would call focused
	var workspaces []niriWorkspace
	if err := niriRequest("Workspaces", &workspaces); err != nil {
		return nil, err
	}

	for _, workspace := range workspaces {
		if !workspace.IsFocused || workspace.ActiveWindowID == nil {
			continue
		}

		var windows []niriWindow
		if err := niriRequest("Windows", &windows); err != nil {
			return nil, err
		}

		for _, window := range windows {
			if window.ID == *workspace.ActiveWindowID {
				return &window, nil
			}
		}
	}

	return nil, nil
}

// niriRequest sends a request without parameters. Its reply has the same name
func niriRequest(name string, result interface{}) error {
	conn, err := connectToNiri()
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(niriRequestTimeout)); err != nil {
		return fmt.Errorf("set niri IPC deadline: %w", err)
	}

	if _, err := conn.Write([]byte("\"" + name + "\"\n")); err != nil {
		return fmt.Errorf("write niri IPC request: %w", err)
	}

	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("read niri IPC reply: %w", err)
	}

	var reply niriReply
	if err := json.Unmarshal(line, &reply); err != nil {
		return fmt.Errorf("parse niri IPC reply: %w", err)
	}

	if reply.Err != nil {
		return fmt.Errorf("niri IPC error: %s", *reply.Err)
	}

	content, ok := reply.Ok[name]
	if !ok {
		return fmt.Errorf("unexpected niri IPC reply: %s", strings.TrimSpace(string(line)))
	}

	if err := json.Unmarshal(content, result); err != nil {
		return fmt.Errorf("parse niri IPC reply: %w", err)
	}

	return nil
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
