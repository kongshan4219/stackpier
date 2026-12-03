package workload_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/kongshan4219/stackpier/internal/remote"
)

const (
	m4Dial         = "LC_ALL=C env -u DOCKER_CONTEXT DOCKER_HOST='unix:///run/engine.sock' docker system dial-stdio"
	m4DirectoryAPI = "/v1.48"
	m4StateAPI     = "/v1.41"
)

func m4ProjectFilter(project string) string {
	return "filters=" + url.QueryEscape(`{"label":["com.docker.compose.project=`+project+`"]}`)
}

var m4LocalVolumes = m4DirectoryAPI + "/volumes?filters=" + url.QueryEscape(`{"driver":["local"]}`)

// Each stream handles one dial. Parse the request before making any response
// readable: a canned response sequence can't detect skipped or misplaced GETs.
type m4EngineStream struct {
	request, response bytes.Buffer
	reply             func(*http.Request) (int, any)
}

func (s *m4EngineStream) Read(p []byte) (int, error) { return s.response.Read(p) }

func (s *m4EngineStream) Write(p []byte) (int, error) {
	s.request.Write(p)
	if !bytes.Contains(s.request.Bytes(), []byte("\r\n\r\n")) {
		return len(p), nil
	}
	r := bufio.NewReader(&s.request)
	req, err := http.ReadRequest(r)
	if err != nil {
		return 0, err
	}
	code, value := s.reply(req) // record even if the driver never reads the receipt
	if s.response.Len() != 0 || r.Buffered() != 0 || s.request.Len() != 0 {
		return 0, fmt.Errorf("unexpected pipelined Engine request")
	}
	body, err := json.Marshal(value)
	if err != nil {
		return 0, err
	}
	fmt.Fprintf(&s.response, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", code, http.StatusText(code), len(body))
	s.response.Write(body)
	return len(p), nil
}

func (f *m4FakeRemote) ExecDuplex(ctx context.Context, target remote.Target, cmd string, exchange func(io.ReadWriter) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	record := func(line string) {
		f.commands = append(f.commands, m4RecordedCmd{ServerID: target.ServerID, Cmd: line})
	}
	record(cmd)
	if cmd != m4Dial {
		return fmt.Errorf("unexpected Engine dial: %s", cmd)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return exchange(&m4EngineStream{reply: func(req *http.Request) (int, any) {
		record(req.Method + " " + req.RequestURI)
		if req.Method != http.MethodGet {
			return 405, nil
		}
		switch req.RequestURI {
		case "/version":
			return 200, map[string]string{"ApiVersion": "1.48", "MinAPIVersion": "1.41"}
		case m4DirectoryAPI + "/info", m4StateAPI + "/info":
			return 200, map[string]string{"ID": f.engineStreamID}
		case m4DirectoryAPI + "/containers/json?all=1", m4StateAPI + "/containers/json?all=1":
			rows := []any{}
			for _, id := range strings.Fields(f.globalContainerList) {
				rows = append(rows, map[string]any{"Id": id, "Labels": map[string]string{}, "Mounts": []any{}})
			}
			return 200, rows
		case m4LocalVolumes:
			rows := []any{}
			for _, name := range slices.Sorted(maps.Keys(f.volumeBindDevices)) {
				rows = append(rows, f.volumeDetail(name))
			}
			return 200, map[string]any{"Volumes": rows, "Warnings": f.volumeWarnings}
		}
		if req.URL.Query().Has("filters") && (req.URL.Path == m4DirectoryAPI+"/networks" || req.URL.Path == m4DirectoryAPI+"/containers/json") {
			return 200, []any{}
		}
		for _, api := range []string{m4DirectoryAPI, m4StateAPI} {
			if name, ok := strings.CutPrefix(req.RequestURI, api+"/volumes/"); ok {
				if _, exists := f.volumeBindDevices[name]; exists {
					return 200, f.volumeDetail(name)
				}
				return 404, map[string]string{"message": "get " + name + ": no such volume"}
			}
		}
		return 400, nil
	}})
}

func (f *m4FakeRemote) volumeDetail(name string) map[string]any {
	var opts, labels map[string]string
	if device := f.volumeBindDevices[name]; device != "" {
		opts = map[string]string{"type": "none", "device": device, "o": "bind,ro"}
	}
	if project := f.volumeProjects[name]; project != "" {
		labels = map[string]string{"com.docker.compose.project": project}
	}
	return map[string]any{"Name": name, "Driver": "local", "Scope": "local", "Mountpoint": "/var/lib/docker/volumes/" + name + "/_data", "Options": opts, "Labels": labels}
}

func m4BackingRequests(names ...string) []string {
	requests := []string{"GET /version", "GET " + m4DirectoryAPI + "/info", "GET " + m4DirectoryAPI + "/containers/json?all=1", "GET " + m4LocalVolumes}
	for _, name := range names {
		requests = append(requests, "GET "+m4DirectoryAPI+"/volumes/"+name)
	}
	return requests
}

func m4DirectoryRequests(project string, names ...string) []string {
	filter := m4ProjectFilter(project)
	return append(m4BackingRequests(names...), "GET "+m4DirectoryAPI+"/containers/json?all=1&"+filter, "GET "+m4DirectoryAPI+"/networks?"+filter)
}

// Return the trace after this exchange so callers can check any separate
// released-volume state recheck. Never join requests across two dials.
func (f *m4FakeRemote) assertDirectoryInventory(t *testing.T, serverID, slug string, removed bool, requests []string) []string {
	t.Helper()
	cmds := f.commandsFor(serverID)
	down := slices.IndexFunc(cmds, func(cmd string) bool {
		return strings.Contains(cmd, "docker compose") && strings.Contains(cmd, "-p 'stackpier-"+slug+"'") && strings.Contains(cmd, " down")
	})
	dial := slices.Index(cmds, m4Dial)
	end := dial + 1 + len(requests)
	if down < 0 || dial <= down || end > len(cmds) || !slices.Equal(cmds[dial+1:end], requests) || (end < len(cmds) && strings.HasPrefix(cmds[end], "GET ")) {
		t.Fatalf("want one post-down dial with requests %v, trace: %v", requests, cmds)
	}
	rm := slices.IndexFunc(cmds, func(cmd string) bool { return strings.Contains(cmd, "rm -rf -- '/opt/stackpier/workloads/"+slug+"'") })
	if (rm >= 0) != removed || (removed && rm < end) {
		t.Fatalf("directory removal=%t, want %t after inventory: %v", rm >= 0, removed, cmds)
	}
	for i, cmd := range cmds[down+1:] {
		if strings.HasPrefix(cmd, "DELETE ") {
			t.Fatalf("directory check attempted Engine mutation: %s", cmd)
		}
		if rm >= 0 && down+1+i < rm && (strings.Contains(cmd, "docker container ") || strings.Contains(cmd, "docker volume ") || strings.Contains(cmd, "docker network ") || cmd == m4Dial && down+1+i != dial) {
			t.Fatalf("directory clearance used another Engine connection: %s", cmd)
		}
	}
	return cmds[end:]
}
