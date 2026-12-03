package driver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/remote"
)

// Moby v28.5.2 api/server/router/volume/volume_routes.go: getVolumeByName
// and deleteVolumes gate the cluster backend on clusterVolumesVersion (1.42).
// A non-forced local miss at 1.41 cannot resolve a different Swarm ID prefix.
// Pin the URL, not a negotiation hint; never retry at a newer version.
const localVolumeAPI = "/v1.41"

// encoding/json ordinarily takes the last duplicate. An ambiguous identity or
// daemon diagnostic must not authorize a mutation or qualify as a receipt.
type boundString string

func (s *boundString) UnmarshalJSON(b []byte) error {
	if *s != "" || json.Unmarshal(b, (*string)(s)) != nil || *s == "" {
		return errors.New("invalid Docker API string field")
	}
	return nil
}

func unconfirmedDelete() error {
	return dockerUnavailableError("volume_delete_unconfirmed", "no confirmed Docker volume deletion receipt")
}

func (d *DockerComposeDriver) deleteBoundVolume(ctx context.Context, target remote.Target, priv dockerPrivilege, name string) (string, error) {
	exec, ok := d.exec.(remote.DuplexExecutor)
	if !ok {
		return "unknown", dockerUnavailableError("docker_engine_unconfirmed", "cannot verify the Engine on the deletion connection")
	}
	state, receiptErr := "unknown", unconfirmedDelete()
	cmd := cLocaleCmd(priv.dockerEnv() + "docker system dial-stdio")
	err := exec.ExecDuplex(ctx, target, cmd, func(stream io.ReadWriter) error {
		state, receiptErr = boundVolumeExchange(ctx, stream, priv.engine.ID, name)
		return receiptErr
	})
	if err != nil && !errors.Is(err, receiptErr) {
		return "unknown", mapRemoteError(safeComposeExecError(err))
	}
	return state, receiptErr
}

func boundVolumeExchange(ctx context.Context, stream io.ReadWriter, engineID, name string) (string, error) {
	// checkedVolume already checked the name and compared priv.engine to the
	// deployment binding. A fresh dial to that socket may reach another Engine.
	info, body, err := boundRequest(ctx, stream, http.MethodGet, localVolumeAPI+"/info", 2<<20)
	var identity struct{ ID boundString }
	if err != nil || info.StatusCode != http.StatusOK || info.Close || json.Unmarshal(body, &identity) != nil || identity.ID == "" {
		return "unknown", dockerUnavailableError("docker_engine_unconfirmed", "cannot verify the Engine on the deletion connection")
	}
	if string(identity.ID) != engineID {
		return "unknown", dockerUnavailableError("docker_engine_changed", "Docker Engine differs from the workload deployment")
	}
	res, body, err := boundRequest(ctx, stream, http.MethodDelete, localVolumeAPI+"/volumes/"+name, 64<<10)
	if err != nil {
		return "unknown", unconfirmedDelete()
	}
	if res.StatusCode == http.StatusNoContent && len(res.TransferEncoding) == 0 && (res.Header.Get("Content-Length") == "" || res.Header.Get("Content-Length") == "0") {
		return "deleted", nil
	}
	var diag struct{ Message boundString }
	if json.Unmarshal(body, &diag) != nil || diag.Message == "" {
		return "unknown", unconfirmedDelete()
	}
	msg := string(diag.Message)
	switch res.StatusCode {
	case http.StatusNotFound:
		if msg == "get "+name+": no such volume" {
			return "absent", nil
		}
	case http.StatusConflict:
		busy := "remove " + name + ": volume is in use"
		if msg == busy || strings.HasPrefix(msg, busy+" - [") && strings.HasSuffix(msg, "]") {
			return volumeInUse()
		}
	default:
		if res.StatusCode >= 400 && res.StatusCode < 600 {
			return "failed", apperr.New(http.StatusInternalServerError, apperr.CodeInternalError, "Docker Engine rejected volume deletion", nil)
		}
	}
	return "unknown", unconfirmedDelete()
}

// No Transport, redirects, API negotiation or replay. Limit the entire wire
// response (including status line, headers and chunk framing), not just JSON.
// Nothing is pipelined, so there must not be a buffered subsequent response.
func boundRequest(ctx context.Context, stream io.ReadWriter, method, path string, limit int64) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Close = method == http.MethodDelete
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := req.Write(stream); err != nil {
		return nil, nil, err
	}
	wire := &io.LimitedReader{R: stream, N: limit + 1}
	r := bufio.NewReader(wire)
	res, err := http.ReadResponse(r, req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, nil, err
	}
	if wire.N == 0 || r.Buffered() != 0 || res.Proto != "HTTP/1.1" {
		return nil, nil, errors.New("invalid Docker API response")
	}
	return res, body, nil
}
