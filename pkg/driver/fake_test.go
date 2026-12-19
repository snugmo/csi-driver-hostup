// SPDX-License-Identifier: Apache-2.0
//
// In-memory fake of the HostUp v2 volume/disk endpoints, used to exercise the
// driver services without a real account. It implements just enough of the
// API (list/get/create/delete, attach/detach, disks) for the controller
// flows, with RFC 7807-shaped error responses.
package driver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/snugmo/csi-driver-hostup/pkg/hostup/api"
)

type fakeHostUp struct {
	t      *testing.T
	srv    *httptest.Server
	client *api.Client

	mu       sync.Mutex
	volumes  map[string]api.Volume
	order    []string
	disks    map[string][]api.Disk
	slotByID map[string]string // volumeID -> chosen disk slot name
	nextID   int

	attachCalls int
}

func newFakeHostUp(t *testing.T) *fakeHostUp {
	f := &fakeHostUp{
		t:        t,
		volumes:  map[string]api.Volume{},
		disks:    map[string][]api.Disk{},
		slotByID: map[string]string{},
		nextID:   1,
	}
	f.srv = httptest.NewServer(f.handler())
	t.Cleanup(f.srv.Close)
	f.client = api.New("test-key", api.WithBaseURL(f.srv.URL), api.WithRetry(1, time.Millisecond))
	return f
}

func (f *fakeHostUp) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()

		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")

		if len(parts) == 3 && parts[0] == "vps" && parts[2] == "disks" {
			f.serveDisks(w, parts[1])
			return
		}
		if len(parts) >= 1 && parts[0] == "volumes" {
			switch {
			case len(parts) == 1 && r.Method == http.MethodGet:
				f.serveList(w)
				return
			case len(parts) == 1 && r.Method == http.MethodPost:
				f.serveCreate(w, r)
				return
			case len(parts) == 2 && r.Method == http.MethodGet:
				f.serveGet(w, parts[1])
				return
			case len(parts) == 2 && r.Method == http.MethodDelete:
				f.serveDelete(w, parts[1])
				return
			case len(parts) == 4 && parts[2] == "actions" && parts[3] == "attach" && r.Method == http.MethodPost:
				f.serveAttach(w, r, parts[1])
				return
			case len(parts) == 4 && parts[2] == "actions" && parts[3] == "detach" && r.Method == http.MethodPost:
				f.serveDetach(w, parts[1])
				return
			}
		}
		http.NotFound(w, r)
	}
}

func (f *fakeHostUp) serveCreate(w http.ResponseWriter, r *http.Request) {
	var req api.CreateVolumeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.problem(w, http.StatusBadRequest, "Invalid request", "validation_failed")
		return
	}
	id := fmt.Sprintf("vol_fake%03d", f.nextID)
	f.nextID++
	vol := api.Volume{ID: id, Name: req.Name, SizeGB: req.SizeGB, Status: api.VolumeStatusAvailable}
	f.volumes[id] = vol
	f.order = append(f.order, id)
	f.writeJSON(w, http.StatusCreated, vol)
}

func (f *fakeHostUp) serveGet(w http.ResponseWriter, id string) {
	vol, ok := f.volumes[id]
	if !ok {
		f.problem(w, http.StatusNotFound, "Not Found", "not_found")
		return
	}
	f.writeJSON(w, http.StatusOK, vol)
}

func (f *fakeHostUp) serveList(w http.ResponseWriter) {
	vols := make([]api.Volume, 0, len(f.order))
	for _, id := range f.order {
		vols = append(vols, f.volumes[id])
	}
	f.writeJSON(w, http.StatusOK, map[string]any{"data": vols, "hasMore": false, "nextCursor": nil})
}

func (f *fakeHostUp) serveDelete(w http.ResponseWriter, id string) {
	if _, ok := f.volumes[id]; !ok {
		f.problem(w, http.StatusNotFound, "Not Found", "not_found")
		return
	}
	delete(f.volumes, id)
	f.order = removeString(f.order, id)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeHostUp) serveAttach(w http.ResponseWriter, r *http.Request, id string) {
	var req api.AttachVolumeRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.attachCalls++

	vol, ok := f.volumes[id]
	if !ok {
		f.problem(w, http.StatusNotFound, "Not Found", "not_found")
		return
	}
	if vol.Status == api.VolumeStatusAttached {
		f.problem(w, http.StatusConflict, "Conflict", "already_attached")
		return
	}
	vol.Status = api.VolumeStatusAttached
	vpsID := req.VPSID
	vol.AttachedVPSID = &vpsID
	f.volumes[id] = vol

	diskName := req.DiskName
	if diskName == "" {
		diskName = "scsi1"
	}
	f.slotByID[id] = diskName
	f.disks[vpsID] = append(f.disks[vpsID], api.Disk{ID: "vpsdisk_" + id, Name: diskName, Type: "SCSI"})
	w.WriteHeader(http.StatusOK)
}

func (f *fakeHostUp) serveDetach(w http.ResponseWriter, id string) {
	vol, ok := f.volumes[id]
	if !ok {
		f.problem(w, http.StatusNotFound, "Not Found", "not_found")
		return
	}
	if slot, ok := f.slotByID[id]; ok {
		if vpsID := derefString(vol.AttachedVPSID); vpsID != "<none>" {
			f.disks[vpsID] = removeDisk(f.disks[vpsID], slot)
		}
		delete(f.slotByID, id)
	}
	vol.Status = api.VolumeStatusAvailable
	vol.AttachedVPSID = nil
	f.volumes[id] = vol
	w.WriteHeader(http.StatusOK)
}

func (f *fakeHostUp) serveDisks(w http.ResponseWriter, vpsID string) {
	f.writeJSON(w, http.StatusOK, f.disks[vpsID])
}

// putVolume inserts or replaces a volume directly (for test setup).
func (f *fakeHostUp) putVolume(vol api.Volume) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.volumes[vol.ID]; !exists {
		f.order = append(f.order, vol.ID)
	}
	f.volumes[vol.ID] = vol
}

// putDisk appends a disk to a VPS (for test setup).
func (f *fakeHostUp) putDisk(vpsID string, disk api.Disk) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disks[vpsID] = append(f.disks[vpsID], disk)
}

// putRootDisk adds an scsi0 root disk to a VPS (the disk a real VPS always has).
func (f *fakeHostUp) putRootDisk(vpsID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	boot := 1
	f.disks[vpsID] = append(f.disks[vpsID], api.Disk{ID: "vpsdisk_root", Name: "scsi0", Type: "SCSI", BootOrder: &boot})
}

func (f *fakeHostUp) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeHostUp) problem(w http.ResponseWriter, status int, title, code string) {
	f.writeJSON(w, status, map[string]any{"status": status, "title": title, "code": code})
}

func removeString(s []string, v string) []string {
	out := s[:0]
	for _, x := range s {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

func removeDisk(disks []api.Disk, name string) []api.Disk {
	out := disks[:0]
	for _, d := range disks {
		if d.Name != name {
			out = append(out, d)
		}
	}
	return out
}
