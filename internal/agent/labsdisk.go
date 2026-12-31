package agent

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// The labs' disk: every lab that ran here leaves a prepared copy (its
// templates, labs.go), so its next start is quick. How much room they may take
// is the owner's to say, as the CPU and the memory are: POST /local/labs/disk,
// kept in owner.json. Past it the least recently used go (makeRoom).

const (
	// labsDiskMinGB holds the copies of one lab that is a full machine, such
	// as Edorax's Docker labs. Less would only prepare it again at each start.
	labsDiskMinGB = 5
	// labsDiskMaxGB leaves a little of the lab store's own image free.
	labsDiskMaxGB = labStoreGB - 5
)

// labsDisk is what the owner sees of the labs' disk, in the local status.
type labsDisk struct {
	LimitGB    int `json:"limit_gb"`               // the most the prepared labs may take (0: no limit)
	MinGB      int `json:"min_gb"`                 // the limit may be set from this
	MaxGB      int `json:"max_gb"`                 // to this, on this computer
	UsedMB     int `json:"used_mb"`                // what the labs hold now
	FreeMB     int `json:"free_mb,omitempty"`      // free on the owner's own disk (0: not measured)
	KeepFreeGB int `json:"keep_free_gb,omitempty"` // what labs always leave free there, when it is measured
}

// localStatus is what the local API answers: the shared status, and the labs'
// disk with the rest of the labs.
type localStatus struct {
	proto.LocalStatus
	Labs    localLabs `json:"labs"`
	Version string    `json:"version"` // this agent's release (internal/version)
}

type localLabs struct {
	proto.LocalLabs
	Disk *labsDisk `json:"disk,omitempty"` // nil without the lab tools
	// Downloads: how far the labs' downloads are (labsprefetch.go), while
	// the owner shares the machine with labs; nil when it can't run them.
	Downloads *labsDownloads `json:"downloads,omitempty"`
}

// budgetMB is the most the lab store keeps (0: no limit).
func (m *labManager) budgetMB() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.storeMB
}

func (m *labManager) disk() *labsDisk {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	limit, opened := m.storeMB>>10, m.store != nil
	m.mu.Unlock()
	d := &labsDisk{LimitGB: limit, MinGB: labsDiskMinGB, MaxGB: labsDiskMaxGB}
	if opened { // set once (ensureOpen), so it can be read from here on
		d.UsedMB = m.storeUsedMB()
	}
	if m.hostFreeMB != nil {
		if free := m.hostFreeMB(); free >= 0 {
			d.FreeMB, d.KeepFreeGB = free, labHostReserveMB>>10
			d.MaxGB = min(d.MaxGB, (d.UsedMB+max(0, free-labHostReserveMB))>>10)
		}
	}
	d.MaxGB = max(d.MaxGB, d.MinGB, limit)
	return d
}

// setDiskLimit changes the most the prepared labs may take, and removes what
// is past it now; the channel closes once that is done. Copies that labs
// started from in the last minutes stay (labTemplateInUse) and go when the
// next lab is prepared.
func (m *labManager) setDiskLimit(gb int) <-chan struct{} {
	m.mu.Lock()
	m.storeMB = gb << 10
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		m.makeRoom()
		close(done)
	}()
	return done
}

func (a *Agent) handleLabsDisk(w http.ResponseWriter, r *http.Request) {
	var c struct {
		LimitGB int `json:"limit_gb"`
	}
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil || c.LimitGB < labsDiskMinGB || c.LimitGB > labsDiskMaxGB {
		localError(w, http.StatusBadRequest, fmt.Sprintf("limit_gb must be a whole number, %d to %d", labsDiskMinGB, labsDiskMaxGB))
		return
	}
	if a.labs == nil {
		_, why := a.labsPossible()
		localError(w, http.StatusConflict, "this computer can't run labs: "+why)
		return
	}
	a.mu.Lock()
	was := a.labsDiskGB
	a.labsDiskGB = c.LimitGB
	a.mu.Unlock()
	if err := a.saveOwner(); err != nil { // kept, so a restart keeps the same
		a.mu.Lock()
		a.labsDiskGB = was
		a.mu.Unlock()
		localError(w, http.StatusInternalServerError, "could not save the limit: "+err.Error())
		return
	}
	log.Printf("owner lets prepared labs take up to %d GB of disk", c.LimitGB)
	a.labs.setDiskLimit(c.LimitGB)
	writeLocal(w, a.freshLocalStatus())
}
