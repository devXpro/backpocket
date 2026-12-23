package fakeworld

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// EnvURL is set in the environment of the fake adb: the World's adb endpoint.
const EnvURL = "BACKPOCKET_FAKEADB_URL"

// Serial is the fake router's adb serial.
const Serial = "FAKE0U60PRO"

// exitMarker is what the installer appends to every shell command: the old
// adbd on the router doesn't pass exit codes back.
const exitMarker = "; printf '\\n__BP_EXIT=%s\\n' $?"

type adbRequest struct {
	Args []string `json:"args"`
	Data []byte   `json:"data,omitempty"` // the local file of a push
}

type adbReply struct {
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
	Code   int    `json:"code"`
}

// RunAdbIfChild turns this process into the fake adb when EnvURL is set: it
// sends its arguments to the World and exits with the World's answer.
func RunAdbIfChild() {
	url := os.Getenv(EnvURL)
	if url == "" {
		return
	}
	req := adbRequest{Args: os.Args[1:]}
	args := req.Args
	if len(args) >= 2 && args[0] == "-s" {
		args = args[2:]
	}
	if len(args) == 3 && args[0] == "push" {
		data, err := os.ReadFile(args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "adb: error: cannot stat '%s': No such file or directory\n", args[1])
			os.Exit(1)
		}
		req.Data = data
	}
	body, _ := json.Marshal(req)
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake adb:", err)
		os.Exit(1)
	}
	var reply adbReply
	_ = json.NewDecoder(resp.Body).Decode(&reply)
	_ = resp.Body.Close()
	_, _ = os.Stdout.WriteString(reply.Stdout)
	_, _ = os.Stderr.WriteString(reply.Stderr)
	os.Exit(reply.Code)
}

// AdbEnv is the environment the fake adb needs. Under -race a child would
// otherwise sleep a second at every exit (atexit_sleep_ms).
func (w *World) AdbEnv() []string {
	return []string{EnvURL + "=" + w.ADB.URL, "GORACE=atexit_sleep_ms=0"}
}

func (w *World) serveADB(rw http.ResponseWriter, r *http.Request) {
	var req adbRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(rw, "bad", http.StatusBadRequest)
		return
	}
	w.Lock()
	delay := w.ShellDelay
	w.Unlock()
	time.Sleep(delay)
	reply, after := w.adb(req)
	_ = json.NewEncoder(rw).Encode(reply)
	if after != nil {
		after()
	}
}

func (w *World) deviceVisible() bool {
	return w.USBMode == "debug" && w.DataCable && !w.Unreachable
}

// adb runs one adb invocation; after, when set, runs once the answer is out.
func (w *World) adb(req adbRequest) (adbReply, func()) {
	w.Lock()
	defer w.Unlock()
	args := req.Args
	w.ADBLog = append(w.ADBLog, strings.Join(args, " "))
	serial := ""
	if len(args) >= 2 && args[0] == "-s" {
		serial, args = args[1], args[2:]
	}
	if len(args) == 0 {
		return adbReply{Stderr: "adb: no command\n", Code: 1}, nil
	}
	switch args[0] {
	case "version":
		return adbReply{Stdout: "Android Debug Bridge version 1.0.41\nVersion 37.0.3-fake\n"}, nil
	case "start-server", "kill-server":
		return adbReply{}, nil
	case "devices":
		var b strings.Builder
		b.WriteString("List of devices attached\n")
		for _, d := range w.OtherDevices {
			fmt.Fprintf(&b, "%s\tdevice usb:2-1 product:phone model:Pixel device:phone transport_id:9\n", d)
		}
		if w.deviceVisible() {
			if w.NoPermission {
				fmt.Fprintf(&b, "%s\tno permissions (missing udev rules? user is in the plugdev group); see [http://developer.android.com/tools/device.html] usb:1-1\n", Serial)
			} else {
				fmt.Fprintf(&b, "%s\tdevice usb:1-1 product:MU5250 model:MU5250 device:MU5250 transport_id:1\n", Serial)
			}
		}
		b.WriteString("\n")
		return adbReply{Stdout: b.String()}, nil
	}
	if serial != Serial || !w.deviceVisible() || w.NoPermission {
		return adbReply{Stderr: fmt.Sprintf("adb: device '%s' not found\n", serial), Code: 1}, nil
	}
	switch args[0] {
	case "push":
		if len(args) != 3 {
			return adbReply{Stderr: "adb: usage: push LOCAL REMOTE\n", Code: 1}, nil
		}
		w.Files[args[2]] = req.Data
		return adbReply{Stdout: fmt.Sprintf("%s: 1 file pushed, 0 skipped.\n", args[1])}, nil
	case "shell":
		cmd := strings.Join(args[1:], " ")
		if !strings.HasSuffix(cmd, exitMarker) {
			return adbReply{Stderr: "fake adb: shell commands must end with the exit marker\n", Code: 1}, nil
		}
		out, code, after := w.shell(strings.TrimSuffix(cmd, exitMarker))
		out += fmt.Sprintf("\n__BP_EXIT=%d\n", code)
		// The router's adbd speaks through a pty: CRLF line ends, exit status 0.
		return adbReply{Stdout: strings.ReplaceAll(out, "\n", "\r\n")}, after
	}
	return adbReply{Stderr: "adb: unknown command " + args[0] + "\n", Code: 1}, nil
}

// splitWords is a tiny shell word splitter: spaces, single quotes.
func splitWords(s string) []string {
	var words []string
	var cur strings.Builder
	in, quoted := false, false
	for _, r := range s {
		switch {
		case r == '\'':
			in = !in
			quoted = true
		case r == ' ' && !in:
			if cur.Len() > 0 || quoted {
				words = append(words, cur.String())
			}
			cur.Reset()
			quoted = false
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 || quoted {
		words = append(words, cur.String())
	}
	return words
}

func jsonOut(v any) string {
	b, _ := json.Marshal(v)
	return string(b) + "\n"
}

// shell runs one command the installer sends. Unknown commands fail, so a
// test notices anything the fake doesn't model.
func (w *World) shell(cmd string) (string, int, func()) {
	words := splitWords(cmd)
	if len(words) == 0 {
		return "", 0, nil
	}
	switch words[0] {
	case "mkdir":
		return "", 0, nil
	case "chmod":
		for _, p := range words[2:] {
			if _, ok := w.Files[p]; !ok {
				return "chmod: " + p + ": No such file or directory\n", 1, nil
			}
		}
		return "", 0, nil
	case "sha256sum":
		b, ok := w.Files[words[1]]
		if !ok {
			return "sha256sum: " + words[1] + ": No such file or directory\n", 1, nil
		}
		return sum(b) + "  " + words[1] + "\n", 0, nil
	case "test":
		if w.exists(words[2]) {
			return "", 0, nil
		}
		return "", 1, nil
	case "mv":
		b, ok := w.Files[words[1]]
		if !ok {
			return "mv: can't rename '" + words[1] + "': No such file or directory\n", 1, nil
		}
		delete(w.Files, words[1])
		w.Files[words[2]] = b
		return "", 0, nil
	case "rm":
		for _, p := range words[2:] {
			w.remove(p)
		}
		return "", 0, nil
	case "ls":
		dir := strings.TrimRight(words[len(words)-1], "/") + "/"
		var names []string
		for p, b := range w.Files {
			name, ok := strings.CutPrefix(p, dir)
			switch {
			case !ok || strings.Contains(name, "/"):
			case words[1] == "-1":
				names = append(names, name)
			default:
				names = append(names, fmt.Sprintf("-rw-r--r--    1 root     root     %8d Dec 23 12:00 %s", len(b), name))
			}
		}
		if len(names) == 0 {
			return "ls: " + dir + ": No such file or directory\n", 1, nil
		}
		sort.Strings(names)
		return strings.Join(names, "\n") + "\n", 0, nil
	case "tail", "cat":
		p := words[len(words)-1]
		b, ok := w.Files[p]
		if !ok {
			return words[0] + ": " + p + ": No such file or directory\n", 1, nil
		}
		return string(b), 0, nil
	case "ubus":
		return w.ubusShell(words)
	}
	if b, ok := w.Files[words[0]]; ok && len(words) >= 2 {
		return w.backpocket(b, words[1:])
	}
	return "sh: " + words[0] + ": not found\n", 127, nil
}

func (w *World) remove(p string) {
	delete(w.Files, p)
	prefix := strings.TrimRight(p, "/") + "/"
	for f := range w.Files {
		if strings.HasPrefix(f, prefix) {
			delete(w.Files, f)
		}
	}
}

func (w *World) ubusShell(words []string) (string, int, func()) {
	if len(words) < 4 || words[1] != "call" {
		return "ubus: usage\n", 1, nil
	}
	var args map[string]any
	if len(words) >= 5 {
		if err := json.Unmarshal([]byte(words[4]), &args); err != nil {
			return "Failed to parse message data\n", 255, nil
		}
	}
	switch words[2] + " " + words[3] {
	case "zwrt_mc.device.manager device_reboot":
		if args["moduleName"] != "web" {
			return "Command failed: Invalid argument\n", 2, nil
		}
		return jsonOut(map[string]any{"result": "success"}), 0, func() { go w.reboot() }
	case "uci get":
		if args["config"] == "zwrt_zte_dm" && args["section"] == "dm_update" {
			return jsonOut(map[string]any{"values": map[string]any{"dm_update_mode": w.AutoUpdate}}), 0, nil
		}
		if args["config"] == "zwrt_common_info" && args["section"] == "common_config" {
			return jsonOut(map[string]any{"values": map[string]any{"model_name": w.Model,
				"integrate_version": w.Firmware, "wa_inner_version": "BD_" + strings.ReplaceAll(w.Firmware, "_", "")}}), 0, nil
		}
	case "zwrt_zte_dm set_update_mode":
		mode, _ := args["dm_update_mode"].(string)
		if mode != "0" && mode != "1" {
			return "Command failed: Invalid argument\n", 2, nil
		}
		w.AutoUpdate = mode
		return jsonOut(map[string]any{"result": "success"}), 0, nil
	case "zwrt_bsp.usb set":
		if mode, _ := args["mode"].(string); mode == "user" || mode == "rndis" {
			w.USBMode = mode
			w.USBSets = append(w.USBSets, mode)
			return jsonOut(map[string]any{"result": "success"}), 0, nil
		}
	}
	return "Command failed: Method not found\n", 3, nil
}

// backpocket answers the router-side command contract (CORE-BRIEF task 5).
func (w *World) backpocket(content []byte, args []string) (string, int, func()) {
	version := stubVersion(content)
	fail := func(code, msg string) (string, int, func()) {
		return jsonOut(map[string]string{"error": code, "message": msg}), 1, nil
	}
	switch strings.Join(args, " ") {
	case "selftest":
		if bytes.Contains(content, []byte("selftest-fail")) {
			return "exec format error\n", 126, nil
		}
		return jsonOut(map[string]any{"ok": true, "version": version, "commit": "abc1234", "arch": "arm64"}), 0, nil
	case "version":
		return jsonOut(map[string]string{"version": version, "commit": "abc1234"}), 0, nil
	case "selfcheck":
		problems := append([]string{}, w.Problems...)
		conflicts := append([]string{}, w.Conflicts...)
		bpVersion := ""
		if b, ok := w.Files["/data/backpocket/backpocket"]; ok {
			bpVersion = stubVersion(b)
		}
		return jsonOut(map[string]any{
			"model": w.Model, "firmware": "BD_" + strings.ReplaceAll(w.Firmware, "_", ""),
			"supported": w.Model == "MU5250", "data_free_mb": 812,
			"tools":    map[string]bool{"tc": true, "iw": true, "ip": true, "ubus": true, "ifb": true},
			"rc_local": map[string]any{"present": true, "writable": true, "hook": hookState(w.Hook), "legacy_hook": w.Hook == "legacy"},
			"installs": map[string]any{
				"homenet":    map[string]any{"present": w.exists("/data/homenet"), "version": "", "running": w.BP == BPLegacy, "disabled": false},
				"backpocket": map[string]any{"present": w.exists("/data/backpocket"), "version": bpVersion, "running": w.backpocketRunning(), "disabled": w.exists("/data/backpocket/DISABLE")},
			},
			"conflicts": conflicts, "problems": problems,
		}), 0, nil
	case "hook status":
		return jsonOut(map[string]any{"hook": hookState(w.Hook), "changed": false}), 0, nil
	case "hook install", "hook install --fresh":
		w.HookCalls = append(w.HookCalls, strings.Join(args, " "))
		if w.UnusualRC {
			return fail("rclocal_unusual", "/etc/rc.local is not shaped like the stock file")
		}
		if !w.exists("/data/backpocket") {
			return fail("no_install", "/data/backpocket is missing")
		}
		changed := w.Hook != "installed"
		w.Hook = "installed"
		w.Files["/data/backpocket/rc.local.bak"] = w.Files["/etc/rc.local"]
		w.rcEdit(true)
		// Installing the hook lifts the boot guard and a stop; --fresh (new
		// files were just placed) also clears the update leftovers.
		drop := []string{"DISABLE", "STOP", "failed-boots"}
		if len(args) == 3 {
			drop = append(drop, "backpocket.prev", "start.sh.prev", "pending-update", "pending-fails", "rolled-back")
		}
		for _, name := range drop {
			if _, ok := w.Files["/data/backpocket/"+name]; ok {
				delete(w.Files, "/data/backpocket/"+name)
				changed = true
			}
		}
		return jsonOut(map[string]any{"hook": "installed", "changed": changed}), 0, nil
	case "hook remove":
		if w.UnusualRC {
			return fail("rclocal_unusual", "/etc/rc.local is not shaped like the stock file")
		}
		changed := w.Hook != "absent"
		w.Hook = "absent"
		w.rcEdit(false)
		return jsonOut(map[string]any{"hook": "absent", "changed": changed}), 0, nil
	case "migrate":
		if !w.exists("/data/homenet") {
			return jsonOut(map[string]any{"migrated": false, "items": []string{}}), 0, nil
		}
		if w.backpocketRunning() {
			return fail("backpocket_running", "a Backpocket daemon runs from /data/backpocket")
		}
		var items []string
		for p, b := range w.Files {
			if name, ok := strings.CutPrefix(p, "/data/homenet/"); ok {
				if name != "homenet" && name != "start.sh" {
					w.Files["/data/backpocket/"+name] = b
					items = append(items, name)
				}
			}
		}
		sort.Strings(items)
		w.remove("/data/homenet")
		w.Files["/data/backpocket/rc.local.bak"] = w.Files["/etc/rc.local"]
		w.rcEdit(w.Hook == "installed")
		if w.Hook == "legacy" {
			w.Hook = "absent"
		}
		return jsonOut(map[string]any{"migrated": true, "items": items}), 0, nil
	case "uninstall":
		var removed []string
		for _, dir := range []string{"/data/backpocket", "/data/homenet"} {
			if w.exists(dir) {
				w.remove(dir)
				removed = append(removed, dir)
			}
		}
		out := map[string]any{"removed": removed}
		switch {
		case w.Hook != "absent" && w.UnusualRC:
			out["hook_left"] = true // an unusual rc.local keeps its line; harmless without the folder
		case w.Hook != "absent":
			out["removed"] = append([]string{"hook"}, removed...)
			w.Hook = "absent"
			w.rcEdit(false)
		}
		return jsonOut(out), 0, nil
	}
	return jsonOut(map[string]string{"error": "usage", "message": "unknown command"}), 2, nil
}

// Status is a short summary for test failure messages.
func (w *World) Status() string {
	w.Lock()
	defer w.Unlock()
	return "usb=" + w.USBMode + " hook=" + w.Hook + " bp=" + w.BP + " rebooted=" + strconv.Itoa(w.Rebooted) +
		" autoupdate=" + w.AutoUpdate + " at=" + time.Now().Format("15:04:05.000")
}

// hookState is rc.local's hook as the commands report it.
func hookState(h string) string {
	if h == "installed" {
		return "installed"
	}
	return "absent"
}

// backpocketRunning: a current daemon serves from /data/backpocket.
func (w *World) backpocketRunning() bool {
	return w.BP == BPCurrent && w.exists("/data/backpocket/backpocket")
}
