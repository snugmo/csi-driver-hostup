// SPDX-License-Identifier: Apache-2.0
package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// observedVolumeJSON is a real GET /volumes/{id} response. The original
// (2026-12-18) ID vol_06h8k5r4ksvymtmnq9b2vkwcmm was retired by HostUp on
// 2026-12-19 (ID-reuse bug); this is the replacement ID for the same disk.
const observedVolumeJSON = `{"id":"vol_06h8k5r4ksvymtmnq9b2vkwcmm","displayId":"vm-11681-disk-3","name":"vm-11681-disk-3","sizeGb":10,"status":"attached","attachedVpsId":"vps_06eyv7ycnkvpp0tvcdw23nyghc","actions":{"canAttach":{"allowed":true,"reason":null},"canDetach":{"allowed":true,"reason":null},"canDelete":{"allowed":false,"reason":"Detach this volume before deleting it."}},"createdAt":null}`

func TestGetVolume(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = w.Write([]byte(observedVolumeJSON))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	vol, err := c.GetVolume(context.Background(), "vol_06h8k5r4ksvymtmnq9b2vkwcmm")
	if err != nil {
		t.Fatal(err)
	}
	if path != "/volumes/vol_06h8k5r4ksvymtmnq9b2vkwcmm" {
		t.Errorf("path = %q", path)
	}
	if vol.ID != "vol_06h8k5r4ksvymtmnq9b2vkwcmm" || vol.SizeGB != 10 || vol.Status != VolumeStatusAttached {
		t.Errorf("volume = %+v", vol)
	}
	if vol.AttachedVPSID == nil || *vol.AttachedVPSID != "vps_06eyv7ycnkvpp0tvcdw23nyghc" {
		t.Errorf("attachedVpsId = %v", vol.AttachedVPSID)
	}
	if vol.Actions.CanDelete.Allowed || vol.Actions.CanDelete.Reason == nil {
		t.Errorf("canDelete gate = %+v", vol.Actions.CanDelete)
	}
	if vol.CreatedAt != nil {
		t.Errorf("createdAt should be nil for the null sample, got %q", *vol.CreatedAt)
	}
}

func TestGetVolumeNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"title":"Not found","code":"not_found","detail":"volume vol_x does not exist"}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.GetVolume(context.Background(), "vol_x")
	if !IsNotFound(err) {
		t.Fatalf("err = %v, want not-found", err)
	}
}

func TestListVolumesPaginates(t *testing.T) {
	var cursors []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cursors = append(cursors, r.URL.Query().Get("cursor"))
		if r.URL.Query().Get("cursor") == "" {
			_, _ = w.Write([]byte(`{"data":[{"id":"vol_1","sizeGb":10,"status":"available"},{"id":"vol_2","sizeGb":20,"status":"available"}],"hasMore":true,"nextCursor":"c2"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"vol_3","sizeGb":30,"status":"available"}],"hasMore":false,"nextCursor":null}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	vols, err := c.ListVolumes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(vols) != 3 {
		t.Fatalf("got %d volumes, want 3", len(vols))
	}
	if vols[2].ID != "vol_3" {
		t.Errorf("third volume = %+v", vols[2])
	}
	if len(cursors) != 2 || cursors[0] != "" || cursors[1] != "c2" {
		t.Errorf("cursors = %v, want [\"\" c2]", cursors)
	}
}

func TestListVolumesStopsOnRepeatedCursor(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = w.Write([]byte(`{"data":[{"id":"vol_1","status":"available"}],"hasMore":true,"nextCursor":"same"}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	vols, err := c.ListVolumes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(vols) != 1 {
		t.Errorf("got %d volumes, want 1 (loop should stop on repeated cursor)", len(vols))
	}
	if requests > 2 {
		t.Errorf("requests = %d, want at most 2", requests)
	}
}

func TestCreateVolume(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/volumes" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		_, _ = w.Write([]byte(observedVolumeJSON))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	vol, err := c.CreateVolume(context.Background(), CreateVolumeRequest{
		Name: "pvc-abc-def", SizeGB: 13, TargetVPSID: "vps_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if vol.ID == "" {
		t.Error("volume not parsed")
	}
	if gotBody["sizeGb"] != float64(13) || gotBody["name"] != "pvc-abc-def" || gotBody["targetVpsId"] != "vps_1" {
		t.Errorf("body = %v", gotBody)
	}
	if _, ok := gotBody["vpsId"]; ok {
		t.Errorf("create body must use targetVpsId, not vpsId: %v", gotBody)
	}
}

func TestAttachDetach(t *testing.T) {
	var method, path string
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		body, _ = io.ReadAll(r.Body)
		// Per the OpenAPI spec both actions answer 202 with a queued job.
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"operation":{"status":"queued","jobId":"job_9","pollUrl":"/api/jobs/job_9"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	op, err := c.AttachVolume(context.Background(), AttachVolumeRequest{VolumeID: "vol_1", VPSID: "vps_1", DiskSlot: "scsi1"})
	if err != nil {
		t.Fatal(err)
	}
	if op.JobID != "job_9" {
		t.Errorf("operation = %+v, want jobId job_9", op)
	}
	if method != http.MethodPost || path != "/volumes/vol_1/actions/attach" {
		t.Errorf("attach: %s %s", method, path)
	}
	var attachBody map[string]any
	_ = json.Unmarshal(body, &attachBody)
	if attachBody["vpsId"] != "vps_1" || attachBody["diskSlot"] != "scsi1" {
		t.Errorf("attach body = %v", attachBody)
	}

	op, err = c.DetachVolume(context.Background(), "vol_1")
	if err != nil {
		t.Fatal(err)
	}
	if op.JobID != "job_9" {
		t.Errorf("operation = %+v", op)
	}
	if method != http.MethodPost || path != "/volumes/vol_1/actions/detach" {
		t.Errorf("detach: %s %s", method, path)
	}
	if len(body) != 0 {
		t.Errorf("detach must send no body, got %q", body)
	}

	// Incomplete attach request is rejected client-side.
	if _, err := c.AttachVolume(context.Background(), AttachVolumeRequest{VolumeID: "vol_1"}); err == nil {
		t.Error("want error for incomplete attach request")
	}
	// Slots outside scsi1..scsi6 are rejected client-side.
	if _, err := c.AttachVolume(context.Background(), AttachVolumeRequest{VolumeID: "vol_1", VPSID: "vps_1", DiskSlot: "scsi7"}); err == nil {
		t.Error("want error for slot scsi7")
	}
}

func TestDeleteVolume(t *testing.T) {
	var method, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		if path == "/volumes/vol_attached" {
			// Per the OpenAPI spec: 400 volume_attached.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"title":"Bad Request","code":"volume_attached","detail":"Detach this volume before deleting it."}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	if err := c.DeleteVolume(context.Background(), "vol_1"); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodDelete || path != "/volumes/vol_1" {
		t.Errorf("delete: %s %s", method, path)
	}

	err := c.DeleteVolume(context.Background(), "vol_attached")
	if !IsVolumeAttached(err) {
		t.Fatalf("err = %v, want volume_attached", err)
	}
	if !strings.Contains(err.Error(), "Detach this volume") {
		t.Errorf("err = %v, want reason", err)
	}
}

func TestGetDisks(t *testing.T) {
	// Abridged real response (2026-12-18).
	const disksJSON = `[{"id":"vpsdisk_1","name":"scsi1","type":"SCSI","device":"/dev/scsi1","guestDevice":"/dev/sdb","isCdrom":false,"bootOrder":null,"capacity":{"totalGb":10,"usedGb":0,"freeGb":10,"usagePercent":0}},{"id":"vpsdisk_0","name":"scsi0","type":"SCSI","device":"/dev/scsi0","guestDevice":"/dev/sda","isCdrom":false,"bootOrder":1,"capacity":{"totalGb":100,"usedGb":0,"freeGb":100,"usagePercent":0}}]`
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = w.Write([]byte(disksJSON))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	disks, err := c.GetDisks(context.Background(), "vps_1")
	if err != nil {
		t.Fatal(err)
	}
	if path != "/vps/vps_1/disks" {
		t.Errorf("path = %q", path)
	}
	if len(disks) != 2 {
		t.Fatalf("got %d disks, want 2", len(disks))
	}
	if disks[0].GuestDevice == nil || *disks[0].GuestDevice != "/dev/sdb" {
		t.Errorf("guestDevice = %v", disks[0].GuestDevice)
	}
	if disks[1].BootOrder == nil || *disks[1].BootOrder != 1 {
		t.Errorf("bootOrder = %v", disks[1].BootOrder)
	}
	if disks[0].Capacity.TotalGB != 10 {
		t.Errorf("capacity = %+v", disks[0].Capacity)
	}
}
