package driver_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// Model a modern Engine which doesn't serve v1.41. Each dial must negotiate
// and identify this stream before any inventory; no response is pre-buffered.
const directoryAPI = "/v1.48"

var localListURI = directoryAPI + "/volumes?filters=" + url.QueryEscape(`{"driver":["local"]}`)

func directoryProjectQuery(slug string) string {
	return "filters=" + url.QueryEscape(`{"label":["com.docker.compose.project=stackpier-`+slug+`"]}`)
}

var projectQuery = directoryProjectQuery("blog")

const allURI = directoryAPI + "/containers/json?all=1"

func (m *mockStreamRemote) ExecDuplex(ctx context.Context, target remote.Target, cmd string, exchange func(io.ReadWriter) error) error {
	if !strings.HasSuffix(cmd, "DOCKER_HOST='unix:///run/test-engine.sock' docker system dial-stdio") {
		return fmt.Errorf("unexpected dial command: %s", cmd)
	}
	step := 0
	return exchange(&directoryFakeStream{reply: func(uri string) (int, any) {
		m.mu.Lock()
		m.cmds = append(m.cmds, recordedCmd{Target: target, Cmd: "GET " + uri})
		m.mu.Unlock()
		step++
		if step == 1 && uri != "/version" || step == 2 && uri != directoryAPI+"/info" {
			return 400, nil
		}
		if fn := m.directoryReply; fn != nil {
			if code, body := fn(uri); code != 0 {
				return code, body
			}
		}
		switch uri {
		case "/version":
			return 200, map[string]string{"ApiVersion": "1.48", "MinAPIVersion": "1.44"}
		case directoryAPI + "/info":
			return 200, map[string]string{"ID": "fixture"}
		case allURI:
			return 200, []any{}
		case localListURI:
			return 200, map[string]any{"Volumes": []any{}, "Warnings": nil}
		default:
			for _, slug := range []string{"demo", "blog", "web"} {
				filter := directoryProjectQuery(slug)
				if uri == allURI+"&"+filter || uri == directoryAPI+"/networks?"+filter {
					return 200, []any{}
				}
			}
			return 400, nil
		}
	}})
}

type directoryFakeStream struct {
	request, response bytes.Buffer
	reply             func(string) (int, any)
}

func (s *directoryFakeStream) Write(p []byte) (int, error) { return s.request.Write(p) }
func (s *directoryFakeStream) Read(p []byte) (int, error) {
	if s.response.Len() == 0 {
		r, err := http.ReadRequest(bufio.NewReader(&s.request))
		if err != nil {
			return 0, err
		}
		if r.Method != "GET" {
			return 0, fmt.Errorf("unexpected method: %s", r.Method)
		}
		status, v := s.reply(r.RequestURI)
		b, err := json.Marshal(v)
		if err != nil {
			return 0, err
		}
		fmt.Fprintf(&s.response, "HTTP/1.1 %d %s\r\nContent-Length: %d\r\n\r\n", status, http.StatusText(status), len(b))
		s.response.Write(b)
	}
	return s.response.Read(p)
}

func directoryVolume(name, device string) map[string]any {
	var options map[string]string
	if device != "" {
		options = map[string]string{"device": device, "o": "ro,rbind,private-option", "type": "none"}
	}
	return map[string]any{"Name": name, "Driver": "local", "Scope": "local", "Mountpoint": "/var/lib/docker/volumes/" + name + "/_data", "Options": options}
}
