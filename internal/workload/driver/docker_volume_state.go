package driver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/kongshan4219/stackpier/internal/remote"
)

// Moby v28.5.2 api/server/router/volume/volume_routes.go: getVolumeByName
// gates the cluster backend on clusterVolumesVersion (1.42).
// A non-forced local miss at 1.41 cannot resolve a different Swarm ID prefix.
// Pin the URL, not a negotiation hint; never retry at a newer version.
const localVolumeAPI = "/v1.41"

// encoding/json ordinarily takes the last duplicate. An ambiguous identity or
// daemon diagnostic must not qualify as a confirmed observation.
type boundString string

func (s *boundString) UnmarshalJSON(b []byte) error {
	if *s != "" || json.Unmarshal(b, (*string)(s)) != nil || *s == "" {
		return errors.New("invalid Docker API string field")
	}
	return nil
}

func (d *DockerComposeDriver) checkedVolume(ctx context.Context, ref WorkloadRef, name string) (string, error) {
	if !inventoryVolumeName.MatchString(name) {
		return "unknown", validationError("name", "invalid_volume_name", "invalid Docker volume name")
	}
	priv, err := d.inventoryEngine(ctx, ref)
	if err != nil {
		return "unknown", err
	}
	exec, ok := d.exec.(remote.DuplexExecutor)
	if !ok {
		return "unknown", unconfirmedVolumeEngine()
	}
	state, checkErr := "unknown", incompleteVolumeInventory()
	cmd := cLocaleCmd(priv.dockerEnv() + "docker system dial-stdio")
	err = exec.ExecDuplex(ctx, ref.Target, cmd, func(stream io.ReadWriter) error {
		state, checkErr = boundVolumeExchange(ctx, stream, priv.engine.ID, name)
		return checkErr
	})
	if err != nil && !errors.Is(err, checkErr) {
		return "unknown", mapRemoteError(safeComposeExecError(err))
	}
	return state, checkErr
}

func unconfirmedVolumeEngine() error {
	return dockerUnavailableError("docker_engine_unconfirmed", "cannot verify the Engine on the volume connection")
}

func boundVolumeExchange(ctx context.Context, stream io.ReadWriter, engineID, name string) (string, error) {
	// checkedVolume already checked the name and compared priv.engine to the
	// deployment binding. A fresh dial to that socket may reach another Engine.
	info, body, err := boundRequest(ctx, stream, localVolumeAPI+"/info", 2<<20)
	var identity struct{ ID boundString }
	if err != nil || info.StatusCode != http.StatusOK || info.Close || json.Unmarshal(body, &identity) != nil || identity.ID == "" {
		return "unknown", unconfirmedVolumeEngine()
	}
	if string(identity.ID) != engineID {
		return "unknown", dockerUnavailableError("docker_engine_changed", "Docker Engine differs from the workload deployment")
	}
	used, err := boundVolumeUsed(ctx, stream, name)
	if err != nil {
		return "unknown", err
	}
	volumePath := localVolumeAPI + "/volumes/" + name
	res, body, err := boundRequest(ctx, stream, volumePath, 1<<20)
	if err != nil {
		return "unknown", incompleteVolumeInventory()
	}
	if !used && res.StatusCode == http.StatusNotFound && boundMessage(body) == "get "+name+": no such volume" {
		return "absent", nil
	}
	var volume struct{ Name boundString }
	if res.StatusCode != http.StatusOK || json.Unmarshal(body, &volume) != nil || string(volume.Name) != name {
		return "unknown", incompleteVolumeInventory()
	}
	if used {
		return "in_use", nil
	}
	return "unused", nil
}

// Use the unfiltered all-container summaries, not full container inspections
// (which include Env). A malformed row after a positive match still vetoes.
func boundVolumeUsed(ctx context.Context, stream io.ReadWriter, name string) (bool, error) {
	used := false
	err := walkBoundContainerSummaries(ctx, stream, localVolumeAPI, func(c boundContainerSummary) error {
		return inventoryAttachments(inventoryContainer{ID: c.ID, Mounts: c.Mounts}, func(m VolumeMount) {
			used = used || m.Name == name
		})
	})
	return err == nil && used, err
}

func boundMessage(body []byte) string {
	var diag struct{ Message boundString }
	if json.Unmarshal(body, &diag) != nil {
		return ""
	}
	return string(diag.Message)
}

// No Transport, redirects, API negotiation or replay. Limit the entire wire
// response (including status line, headers and chunk framing), not just JSON.
// Nothing is pipelined, so there must not be a buffered subsequent response.
func boundRequest(ctx context.Context, stream io.ReadWriter, path string, limit int64) (*http.Response, []byte, error) {
	wire := &io.LimitedReader{R: stream, N: limit + 1}
	r := bufio.NewReader(wire)
	res, err := openBoundResponse(ctx, stream, r, path)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, nil, err
	}
	if wire.N == 0 || r.Buffered() != 0 {
		return nil, nil, errors.New("invalid Docker API response")
	}
	return res, body, nil
}

// The caller supplies a reader over this same stream with the appropriate wire limit.
func openBoundResponse(ctx context.Context, stream io.Writer, r *bufio.Reader, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.Write(stream); err != nil {
		return nil, err
	}
	res, err := http.ReadResponse(r, req)
	if err == nil && res.Proto != "HTTP/1.1" {
		return nil, errors.New("invalid Docker API response")
	}
	return res, err
}
