package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moddengine/whmcs-container-controller/internal/bandwidth"
	"github.com/moddengine/whmcs-container-controller/internal/caddy"
	"github.com/moddengine/whmcs-container-controller/internal/model"
	"github.com/moddengine/whmcs-container-controller/internal/service"
	"github.com/moddengine/whmcs-container-controller/internal/state"
)

func TestBandwidthEndpointRequiresCredentialsAndReportsMeteredHosts(t *testing.T) {
	root := t.TempDir()
	logPath := filepath.Join(root, "access.log")
	if err := os.WriteFile(logPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	adapter := caddy.Adapter{Dir: root, Bandwidth: true, ActiveTemplate: "{hostnames} {\n reverse_proxy unix//run/{service_id}-{slot}/{socket_name}\n}\n", ValidateCommand: []string{"true"}, ReloadCommand: []string{"true"}}
	if err := adapter.Active(t.Context(), "whmcs-123", []string{"example.com"}, "blue", "http.sock"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	collector, err := bandwidth.Open(t.Context(), logPath, filepath.Join(root, "bandwidth.sqlite"), time.UTC, now)
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	controller := (&API{Token: "secret", Logger: slog.Default(), Bandwidth: collector, Manager: &service.Manager{Caddy: adapter}}).Handler()
	request := httptest.NewRequest(http.MethodGet, "/v1/usage/bandwidth", nil)
	response := httptest.NewRecorder()
	controller.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request returned %d", response.Code)
	}
	request.Header.Set("Authorization", "Bearer secret")
	response = httptest.NewRecorder()
	controller.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("uninitialized collector returned %d", response.Code)
	}
	if err := collector.Collect(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	controller.ServeHTTP(response, request)
	var snapshot bandwidth.Snapshot
	if err := json.NewDecoder(response.Body).Decode(&snapshot); err != nil || response.Code != http.StatusOK || len(snapshot.Services) != 1 {
		t.Fatalf("response = %d, %+v, %v", response.Code, snapshot, err)
	}
	usage, ok := snapshot.Services[0].Hostnames["example.com"]
	if !ok || usage.Today.DownloadBytes != 0 {
		t.Fatalf("empty metered hostname usage = %+v, %v", usage, ok)
	}
}

func TestImagePullStatus(t *testing.T) {
	controller := &API{}
	request := httptest.NewRequest(http.MethodGet, "/v1/image/pull", nil)
	response := httptest.NewRecorder()
	controller.pullImageStatus(response, request)
	var status imagePullStatus
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil || status.Status != "idle" {
		t.Fatalf("initial pull status = %#v, %v", status, err)
	}
	controller.setImagePullStatus(imagePullStatus{Status: "failed", Version: "v2", Error: "denied"})
	response = httptest.NewRecorder()
	controller.pullImageStatus(response, request)
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil || status.Status != "failed" || status.Version != "v2" || status.Error != "denied" {
		t.Fatalf("failed pull status = %#v, %v", status, err)
	}
	controller.setImagePullStatus(imagePullStatus{Status: "pending", Version: "v3"})
	request = httptest.NewRequest(http.MethodPost, "/v1/image/pull", strings.NewReader(`{"version":"v4"}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	controller.pullImage(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("concurrent pull returned HTTP %d", response.Code)
	}
}

func TestCurrentBulkUpgrade(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	controller := &API{Manager: &service.Manager{Repo: repo}}
	request := httptest.NewRequest(http.MethodGet, "/v1/bulk-upgrades/current", nil)
	response := httptest.NewRecorder()
	controller.currentBulkUpgrade(response, request)
	var body map[string]any
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil || body["job"] != nil {
		t.Fatalf("empty bulk upgrade = %#v, %v", body, err)
	}
	if err := repo.PutBulkUpgrade(model.BulkUpgradeJob{ID: "job-1", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	controller.currentBulkUpgrade(response, request)
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	job, ok := body["job"].(map[string]any)
	if !ok || job["id"] != "job-1" {
		t.Fatalf("current bulk upgrade = %#v", body)
	}
}

func TestMonitorTokenScopeTamperingAndExpiry(t *testing.T) {
	secret := "controller-secret"
	token, err := signMonitorToken(monitorClaims{ServiceID: "whmcs-405", Origin: "https://billing.example", Expires: time.Now().Add(time.Hour).Unix()}, secret)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := verifyMonitorToken(token, secret)
	if err != nil || claims.ServiceID != "whmcs-405" || claims.Origin != "https://billing.example" {
		t.Fatalf("unexpected claims: %#v, %v", claims, err)
	}
	if _, err := verifyMonitorToken(token+"x", secret); err == nil {
		t.Fatal("accepted tampered token")
	}
	expired, _ := signMonitorToken(monitorClaims{ServiceID: "whmcs-405", Origin: "https://billing.example", Expires: time.Now().Add(-time.Second).Unix()}, secret)
	if _, err := verifyMonitorToken(expired, secret); err == nil {
		t.Fatal("accepted expired token")
	}
	if _, err := validOrigin("https://billing.example/path"); err == nil {
		t.Fatal("accepted an origin with a path")
	}
}
