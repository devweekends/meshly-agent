package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Enroller and identity file: the first run trades the enrollment key for this
// machine's own id and token; later runs read them from identity.json.

type identity struct {
	MachineID string `json:"machine_id"`
	Token     string `json:"token"`
	Mode      string `json:"mode"`
}

// loadOrEnroll reads this machine's identity, or enrolls it; joined says it
// enrolled now.
func (a *Agent) loadOrEnroll(ctx context.Context) (joined bool, err error) {
	path := filepath.Join(a.cfg.StateDir, "identity.json")
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &a.id) == nil && a.id.Token != "" {
		return false, nil
	}
	if a.cfg.Key == "" {
		return false, errors.New("not enrolled yet: pass -key with an enrollment key")
	}
	backoff := time.Second
	for {
		hw := a.host.Read()
		body, _ := json.Marshal(proto.EnrollRequest{Key: a.cfg.Key, Name: a.cfg.Name, CPUMilli: a.cfg.CPUMilli, MemMB: a.cfg.MemMB,
			OS: osName(), HWCPUMilli: hw.HWCPUMilli, HWMemMB: hw.HWMemMB})
		resp, err := a.http.Post(a.cfg.CP+"/agent/v1/enroll", "application/json", bytes.NewReader(body))
		if err == nil {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				var e map[string]string
				json.NewDecoder(resp.Body).Decode(&e)
				return false, fmt.Errorf("enrollment refused: %s", e["error"])
			}
			var er proto.EnrollResponse
			if err := json.NewDecoder(resp.Body).Decode(&er); err != nil {
				return false, err
			}
			a.id = identity{MachineID: er.MachineID, Token: er.Token, Mode: er.Mode}
			b, _ := json.Marshal(a.id)
			if err := os.WriteFile(path, b, 0o600); err != nil {
				return false, err
			}
			log.Printf("enrolled as machine %s (%s mode)", a.id.MachineID, a.id.Mode)
			return true, nil
		}
		log.Printf("enroll: %v; retrying in %s", err, backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return false, ctx.Err()
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}
