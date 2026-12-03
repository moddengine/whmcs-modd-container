package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moddengine/whmcs-container-controller/internal/caddy"
	"github.com/moddengine/whmcs-container-controller/internal/config"
	dockeradapter "github.com/moddengine/whmcs-container-controller/internal/docker"
	"github.com/moddengine/whmcs-container-controller/internal/healthcheck"
	"github.com/moddengine/whmcs-container-controller/internal/metrics"
	"github.com/moddengine/whmcs-container-controller/internal/model"
	"github.com/moddengine/whmcs-container-controller/internal/notify"
	"github.com/moddengine/whmcs-container-controller/internal/state"
	"github.com/moddengine/whmcs-container-controller/internal/zfs"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return fn(request) }

type notifierFunc func(context.Context, string, bool, model.Service, string, string) error

func (fn notifierFunc) Send(ctx context.Context, operation string, success bool, service model.Service, requestID, detail string) error {
	return fn(ctx, operation, success, service, requestID, detail)
}

func testHTTPResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Body: io.NopCloser(strings.NewReader(body))}
}

func TestDeployDomainsReplacesRoutesAndPersistsState(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	adapter := caddy.Adapter{
		Dir: filepath.Join(root, "caddy"), SuspensionRoot: "/srv/suspended",
		ActiveTemplate:  "{hostnames} {\n  reverse_proxy unix//run/{service_id}-{slot}.sock\n}\n",
		ValidateCommand: []string{"true"}, ReloadCommand: []string{"true"},
	}
	service := model.Service{
		ID: "whmcs-123", State: model.Active, Phase: "running", LiveDeploy: "blue", Version: "v1",
		MainDomain: "old.example.com", StagingDomain: "old-example-com.staging.test",
	}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Active(t.Context(), service.ID, domains(service), service.LiveDeploy, "http.sock"); err != nil {
		t.Fatal(err)
	}
	manager := Manager{Repo: repo, Caddy: adapter}
	updated, err := manager.deployDomains(t.Context(), service.ID, "new.example.com", "new-example-com.staging.test")
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(adapter.Path(service.ID))
	if err != nil {
		t.Fatal(err)
	}
	if updated.MainDomain != "new.example.com" || !strings.Contains(string(content), "new.example.com, www.new.example.com, new-example-com.staging.test") || strings.Contains(string(content), "www.new-example-com.staging.test") || strings.Contains(string(content), "old.example.com") {
		t.Fatalf("hostname was not reconciled: service=%#v caddy=%q", updated, content)
	}
	mapping, err := os.ReadFile(filepath.Join(root, "caddy", service.ID+".map"))
	if err != nil || string(mapping) != "new.example.com /run/whmcs-123-blue.sock\nwww.new.example.com /run/whmcs-123-blue.sock\nnew-example-com.staging.test /run/whmcs-123-blue.sock\n" {
		t.Fatalf("hostname map = %q, %v", mapping, err)
	}
	persisted, err := repo.Get(service.ID)
	if err != nil || persisted.MainDomain != updated.MainDomain || persisted.StagingDomain != updated.StagingDomain {
		t.Fatalf("deployed hostname was not persisted: %#v, %v", persisted, err)
	}
}

func TestDeployDomainsCleansOldDNSAfterCaddy(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	adapter := caddy.Adapter{
		Dir: filepath.Join(root, "caddy"), ActiveTemplate: "{hostnames} {\n reverse_proxy unix//run/{service_id}-{slot}.sock\n}\n",
		ValidateCommand: []string{"true"}, ReloadCommand: []string{"true"},
	}
	service := model.Service{
		ID: "whmcs-123", State: model.Active, Phase: "running", LiveDeploy: "blue", Version: "v1",
		MainDomain: "old.example.com", PublicIPv4: "203.0.113.10", Deploy: map[string]model.Deploy{"blue": {}},
	}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Active(t.Context(), service.ID, []string{service.MainDomain}, service.LiveDeploy, "http.sock"); err != nil {
		t.Fatal(err)
	}
	cleanupDone := make(chan bool, 1)
	var cleanupCalls atomic.Int32
	manager := Manager{
		Repo: repo, Caddy: adapter, Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if strings.Contains(request.URL.Path, "old.example.com") {
				content, _ := os.ReadFile(adapter.Path(service.ID))
				if cleanupCalls.Add(1) == 2 {
					cleanupDone <- strings.Contains(string(content), "new.example.com") && !strings.Contains(string(content), "old.example.com")
				}
				return testHTTPResponse(http.StatusNotFound, ""), nil
			}
			value := "new.example.com"
			if strings.HasSuffix(request.URL.Path, "/A") {
				value = service.PublicIPv4
			}
			return testHTTPResponse(http.StatusOK, `{"values":["`+value+`"]}`), nil
		})},
	}
	updated, err := manager.deployDomains(t.Context(), service.ID, "new.example.com", "", service.PublicIPv4)
	if err != nil || updated.MainDomain != "new.example.com" {
		t.Fatalf("domain move = %#v, %v", updated, err)
	}
	select {
	case cleanupAfterCaddy := <-cleanupDone:
		if !cleanupAfterCaddy {
			t.Fatal("old DNS cleanup ran before the new Caddy route")
		}
	case <-time.After(time.Second):
		t.Fatal("old DNS cleanup did not run")
	}
}

func TestDeployDomainsRollsBackFailedCaddyReload(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	adapter := caddy.Adapter{
		Dir: filepath.Join(root, "caddy"), ActiveTemplate: "{hostnames} {\n  reverse_proxy unix//run/{service_id}-{slot}.sock\n}\n",
		ValidateCommand: []string{"true"}, ReloadCommand: []string{"true"},
	}
	service := model.Service{
		ID: "whmcs-123", State: model.Active, Phase: "running", LiveDeploy: "blue", Version: "v1",
		MainDomain: "old.example.com", StagingDomain: "old-example-com.staging.test",
	}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Active(t.Context(), service.ID, domains(service), service.LiveDeploy, "http.sock"); err != nil {
		t.Fatal(err)
	}
	adapter.ReloadCommand = []string{"false"}
	manager := Manager{Repo: repo, Caddy: adapter}
	if _, err := manager.deployDomains(t.Context(), service.ID, "new.example.com", "new-example-com.staging.test"); err == nil {
		t.Fatal("hostname change succeeded despite failed Caddy reload")
	}
	content, _ := os.ReadFile(adapter.Path(service.ID))
	persisted, _ := repo.Get(service.ID)
	if persisted.MainDomain != service.MainDomain || !strings.Contains(string(content), service.MainDomain) || strings.Contains(string(content), "new.example.com") {
		t.Fatalf("failed hostname change was not rolled back: service=%#v caddy=%q", persisted, content)
	}
}

func TestDeployDomainsUpdatesSuspendedRoute(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	adapter := caddy.Adapter{Dir: filepath.Join(root, "caddy"), SuspensionRoot: "/srv/suspended", ValidateCommand: []string{"true"}, ReloadCommand: []string{"true"}}
	service := model.Service{ID: "whmcs-123", State: model.Suspended, Phase: "stopped", MainDomain: "old.example.com", StagingDomain: "old.staging.test"}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	manager := Manager{Repo: repo, Caddy: adapter}
	updated, err := manager.deployDomains(t.Context(), service.ID, "new.example.com", "new.staging.test")
	if err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(adapter.Path(service.ID))
	if updated.MainDomain != "new.example.com" || !strings.Contains(string(content), "new.example.com, www.new.example.com, new.staging.test") || strings.Contains(string(content), "www.new.staging.test") || strings.Contains(string(content), "reverse_proxy") {
		t.Fatalf("suspended hostname was not reconciled: service=%#v caddy=%q", updated, content)
	}
}

func TestRoutingDomainsUsesPendingHostname(t *testing.T) {
	service := model.Service{MainDomain: "old.example.com", StagingDomain: "old.staging.test", TargetMainDomain: "new.example.com", TargetStagingDomain: "new.staging.test"}
	if got := routingDomains(service); !reflect.DeepEqual(got, []string{service.TargetMainDomain, "www." + service.TargetMainDomain, service.TargetStagingDomain}) {
		t.Fatalf("routingDomains() = %#v", got)
	}
	service.StagingDomain, service.TargetStagingDomain = "", ""
	if got := routingDomains(service); !reflect.DeepEqual(got, []string{service.TargetMainDomain, "www." + service.TargetMainDomain}) {
		t.Fatalf("routed empty staging hostname: %#v", got)
	}
	service.TargetMainDomain = ""
	if got := routingDomains(service); !reflect.DeepEqual(got, []string{service.MainDomain, "www." + service.MainDomain}) {
		t.Fatalf("routing without pending hostname: %#v", got)
	}
}

func TestCleanupOldDeployHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	removed := false
	if err := cleanupOldDeploy(ctx, 0, func(ctx context.Context) error {
		removed = true
		return ctx.Err()
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup error = %v", err)
	}
	if removed {
		t.Fatal("old deployment ran after cancellation")
	}
}

func TestRemoveDeployDirsCleansPersistentAndScratchSlots(t *testing.T) {
	root := t.TempDir()
	service := model.Service{
		ID:      "whmcs-123",
		Dataset: model.DatasetRecord{Mountpoint: filepath.Join(root, "sites", "whmcs-123")},
	}
	manager := Manager{ZFS: zfs.Adapter{ScratchMountpoint: filepath.Join(root, "scratch")}}
	for _, path := range []string{
		filepath.Join(service.Dataset.Mountpoint, "site", "data"),
		filepath.Join(service.Dataset.Mountpoint, "blue", "cache"),
		filepath.Join(service.Dataset.Mountpoint, "green", "cache"),
		filepath.Join(manager.ZFS.ScratchPath(service.ID), "blue", "cache"),
		filepath.Join(manager.ZFS.ScratchPath(service.ID), "green", "cache"),
	} {
		if err := os.MkdirAll(path, 0750); err != nil {
			t.Fatal(err)
		}
	}
	if err := manager.removeDeployDirs(service); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(service.Dataset.Mountpoint, "site", "data")); err != nil {
		t.Fatalf("persistent site data was removed: %v", err)
	}
	for _, path := range []string{
		filepath.Join(service.Dataset.Mountpoint, "blue"),
		filepath.Join(service.Dataset.Mountpoint, "green"),
		manager.ZFS.ScratchPath(service.ID),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("deployment directory %q still exists: %v", path, err)
		}
	}
}

func TestDeriveLegacyLifecycleState(t *testing.T) {
	active := model.Service{State: model.Active, Version: "v1", LiveDeploy: "blue", Deploy: map[string]model.Deploy{"blue": {}}}
	derive(&active)
	if active.Phase != "running" || active.Deploy["blue"].Version != "v1" || active.Deploy["blue"].Health != "unknown" {
		t.Fatalf("unexpected active defaults: %#v", active)
	}
	stopped := model.Service{State: model.Suspended}
	derive(&stopped)
	if stopped.Phase != "stopped" {
		t.Fatalf("phase = %q", stopped.Phase)
	}
}

func TestRecoverInterruptedMarksDeferredWorkFailed(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Put(model.Service{ID: "whmcs-1", MatomoID: 42, State: model.Active, Phase: "routing", Operation: "upgrade"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.PutTombstone(model.Tombstone{ID: "whmcs-2", State: model.Deleted, Phase: "deleting", Operation: "delete"}); err != nil {
		t.Fatal(err)
	}
	manager := Manager{Repo: repo}
	if err := manager.RecoverInterrupted(); err != nil {
		t.Fatal(err)
	}
	service, _ := repo.Get("whmcs-1")
	tombstone, _ := repo.GetTombstone("whmcs-2")
	if service.Phase != "failed" || service.MatomoID != 42 || tombstone.Phase != "failed" {
		t.Fatalf("service=%q tombstone=%q", service.Phase, tombstone.Phase)
	}
}

func TestBulkUpgradeMergeRetargetsOnlyQueuedItems(t *testing.T) {
	job := model.BulkUpgradeJob{Items: []model.BulkUpgradeItem{
		{ServiceID: "whmcs-1", Version: "v2", Status: "running"},
		{ServiceID: "whmcs-2", Version: "v2", Status: "queued"},
	}}
	mergeBulkUpgradeItems(&job, model.BulkUpgradeRequest{ServiceIDs: []string{"whmcs-2", "whmcs-3", "whmcs-1"}, Version: "v3", ConfirmDowngrade: true})
	if len(job.Items) != 4 || job.Items[0].Version != "v2" || job.Items[1].Version != "v3" ||
		job.Items[2].ServiceID != "whmcs-3" || job.Items[3].ServiceID != "whmcs-1" || !job.Items[1].ConfirmDowngrade {
		t.Fatalf("unexpected merged queue: %#v", job.Items)
	}
}

func TestBulkUpgradeThirdFailureCancelsRemainingItems(t *testing.T) {
	job := model.BulkUpgradeJob{
		Status: "running", FailureCount: 2,
		Items: []model.BulkUpgradeItem{{Status: "running"}, {Status: "queued"}, {Status: "succeeded"}},
	}
	manager := Manager{}
	if !manager.finishBulkUpgradeItem(&job, 0, "unhealthy") || job.Status != "cancelled" || job.FailureCount != 3 ||
		job.Items[0].Status != "failed" || job.Items[1].Status != "cancelled" || job.Items[2].Status != "succeeded" {
		t.Fatalf("unexpected cancelled queue: %#v", job)
	}
}

func TestBulkUpgradeRequeuesControllerInterruptedItem(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Put(model.Service{
		ID: "whmcs-1", State: model.Active, Phase: "failed", Operation: "upgrade",
		LastError: "controller restarted during deferred operation",
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.PutBulkUpgrade(model.BulkUpgradeJob{
		ID: "job-1", Status: "running", Items: []model.BulkUpgradeItem{{ServiceID: "whmcs-1", Version: "v2", Status: "running"}},
	}); err != nil {
		t.Fatal(err)
	}
	manager := Manager{Repo: repo, Notify: notify.Disabled{}}
	if !manager.runNextBulkUpgrade(t.Context()) {
		t.Fatal("interrupted work was not made runnable")
	}
	job, err := repo.GetBulkUpgrade()
	if err != nil || job.Items[0].Status != "queued" || job.FailureCount != 0 {
		t.Fatalf("recovered queue = %#v, %v", job, err)
	}
}

func TestBulkUpgradeWakeDoesNotDropConsecutiveSignals(t *testing.T) {
	manager := Manager{bulkUpgradeWake: make(chan struct{})}
	first := manager.bulkUpgradeWake
	manager.mu.Lock()
	manager.wakeBulkUpgradeLocked()
	second := manager.bulkUpgradeWake
	manager.wakeBulkUpgradeLocked()
	manager.mu.Unlock()
	for name, wake := range map[string]<-chan struct{}{"first": first, "second": second} {
		select {
		case <-wake:
		default:
			t.Fatalf("%s bulk upgrade wake was dropped", name)
		}
	}
}

func TestNotificationRequiresPersistedState(t *testing.T) {
	root := t.TempDir()
	services := filepath.Join(root, "services")
	repo := state.New(services, filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	notified := make(chan struct{}, 1)
	manager := Manager{Repo: repo, Notify: notifierFunc(func(context.Context, string, bool, model.Service, string, string) error {
		notified <- struct{}{}
		return nil
	})}
	manager.failSync(model.Service{ID: "whmcs-1", Operation: "upgrade"}, "request-1", errors.New("failed"))
	select {
	case <-notified:
	case <-time.After(time.Second):
		t.Fatal("persisted failure did not notify")
	}
	if err := os.RemoveAll(services); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(services, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	manager.failSync(model.Service{ID: "whmcs-1", Operation: "upgrade"}, "request-2", errors.New("failed again"))
	select {
	case <-notified:
		t.Fatal("failed state persistence still notified")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestDomainAndVersionHelpers(t *testing.T) {
	domain, err := NormalizeDomain("WWW.Example.COM.AU.")
	if err != nil || domain != "www.example.com.au" {
		t.Fatalf("NormalizeDomain() = %q, %v", domain, err)
	}
	for _, invalid := range []string{"example", "bad value.com", "x;import.example"} {
		if _, err := NormalizeDomain(invalid); err == nil {
			t.Fatalf("NormalizeDomain(%q) accepted invalid input", invalid)
		}
	}
	if ip, err := NormalizePublicIPv4(" 203.0.113.10 "); err != nil || ip != "203.0.113.10" {
		t.Fatalf("NormalizePublicIPv4() = %q, %v", ip, err)
	}
	for _, invalid := range []string{"", "2001:db8::1", "999.0.0.1"} {
		if _, err := NormalizePublicIPv4(invalid); err == nil {
			t.Fatalf("NormalizePublicIPv4(%q) accepted invalid input", invalid)
		}
	}
	if comparison, ordered := dockeradapter.CompareVersions("v21.6.23", "v21.6.24"); !ordered || comparison >= 0 {
		t.Fatal("numeric downgrade was not detected")
	}
	if _, ordered := dockeradapter.CompareVersions("latest", "v21.6.24"); ordered {
		t.Fatal("unordered tag was treated as ordered")
	}
	if got := deployment("/modd/host/caddy/http/{service_id}-{slot}/http.sock", "whmcs-123", "blue", "v26.1.14").Socket; got != "/modd/host/caddy/http/whmcs-123-blue/nginx.sock" {
		t.Fatalf("legacy deployment socket = %q", got)
	}
	if got := deployment("/modd/host/caddy/http/{service_id}-{slot}/http.sock", "whmcs-123", "blue", "v26.1.15").Socket; got != "/modd/host/caddy/http/whmcs-123-blue/http.sock" {
		t.Fatalf("modern deployment socket = %q", got)
	}
	service := model.Service{State: model.Active, Phase: "running", Version: "v2"}
	if _, err := validateUpgrade(service, model.UpgradeRequest{Version: "v1"}, false); err == nil {
		t.Fatal("Create-style upgrade accepted a downgrade without confirmation")
	}
	if done, err := validateUpgrade(service, model.UpgradeRequest{Version: "v2"}, false); err != nil || !done {
		t.Fatalf("ordinary same-version reconcile was not idempotent: done=%t err=%v", done, err)
	}
	if done, err := validateUpgrade(service, model.UpgradeRequest{Version: "v2"}, true); err != nil || done {
		t.Fatalf("forced same-version deploy was treated as complete: done=%t err=%v", done, err)
	}
	service.Phase, service.Operation, service.Version, service.TargetVersion = "waiting_for_health", "upgrade", "v1", "v2"
	if done, err := validateUpgrade(service, model.UpgradeRequest{Version: "v3"}, false); err != nil || done {
		t.Fatalf("in-progress unhealthy upgrade could not be superseded: done=%t err=%v", done, err)
	}
	if done, err := validateUpgrade(service, model.UpgradeRequest{Version: "v1"}, false); err != nil || done {
		t.Fatalf("in-progress unhealthy upgrade could not be rolled back: done=%t err=%v", done, err)
	}
	service.Phase = "routing"
	if _, err := validateUpgrade(service, model.UpgradeRequest{Version: "v3"}, false); err == nil {
		t.Fatal("upgrade was superseded after routing started")
	}
}

func TestNormalizePackage(t *testing.T) {
	got, err := normalizePackage(map[string]string{"plan": "small|Small Hosting Plan", "email_sends": "500"})
	if err != nil || got["plan"] != "small|Small Hosting Plan" || got["email_sends"] != "500" {
		t.Fatalf("normalizePackage() = %#v, %v", got, err)
	}
	tooMany := make(map[string]string, maxPackageVariables+1)
	for i := range maxPackageVariables + 1 {
		tooMany[fmt.Sprintf("value_%d", i)] = "x"
	}
	for _, values := range []map[string]string{
		{"Bad Code": "x"},
		{"valid": "bad\x00value"},
		{"valid": strings.Repeat("x", maxPackageValueChars+1)},
		tooMany,
	} {
		if _, err := normalizePackage(values); err == nil {
			t.Fatalf("normalizePackage(%#v) accepted invalid input", values)
		}
	}
}

func TestProvisionRejectsInvalidPublicIPv4(t *testing.T) {
	manager := Manager{}
	_, _, err := manager.Provision(t.Context(), "whmcs-123", model.ProvisionRequest{
		MainDomain: "example.com", StagingDomain: " ", PublicIPv4: "2001:db8::1", Version: "v1",
	}, "request-1")
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || !strings.Contains(err.Error(), "public_ipv4") {
		t.Fatalf("Provision() error = %v", err)
	}
}

func testDNSConfig() config.Config {
	return config.Config{DNS: config.DNS{Endpoint: "https://dns.example/modules/addons/whmcs_dns/dns.php", KeyFile: "/run/dns-key"}}
}

func TestDNSAPIWritesWebsiteRecords(t *testing.T) {
	type capturedRequest struct{ method, path, body, key string }
	var requests []capturedRequest
	manager := Manager{
		Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			var body []byte
			if request.Body != nil {
				body, _ = io.ReadAll(request.Body)
			}
			requests = append(requests, capturedRequest{request.Method, request.URL.Path, string(body), request.Header.Get("Auth-Key")})
			if request.Method == http.MethodGet {
				return testHTTPResponse(http.StatusNotFound, ""), nil
			}
			return testHTTPResponse(http.StatusNoContent, ""), nil
		})},
	}
	changed, err := manager.callDNSAPI(t.Context(), "example.com", "203.0.113.10")
	if err != nil || !changed {
		t.Fatal(err)
	}
	want := []capturedRequest{
		{http.MethodGet, "/modules/addons/whmcs_dns/dns.php/record/example.com/A", "", "secret"},
		{http.MethodGet, "/modules/addons/whmcs_dns/dns.php/record/www.example.com/CNAME", "", "secret"},
		{http.MethodPut, "/modules/addons/whmcs_dns/dns.php/record/example.com/A", `{"values":["203.0.113.10"]}`, "secret"},
		{http.MethodDelete, "/modules/addons/whmcs_dns/dns.php/record/example.com/AAAA", "", "secret"},
		{http.MethodDelete, "/modules/addons/whmcs_dns/dns.php/record/www.example.com/A", "", "secret"},
		{http.MethodDelete, "/modules/addons/whmcs_dns/dns.php/record/www.example.com/AAAA", "", "secret"},
		{http.MethodPut, "/modules/addons/whmcs_dns/dns.php/record/www.example.com/CNAME", `{"values":["example.com"]}`, "secret"},
	}
	if !reflect.DeepEqual(requests, want) {
		t.Fatalf("DNS requests = %#v, want %#v", requests, want)
	}
}

func TestDNSAPIFailureStopsSequence(t *testing.T) {
	var calls int
	manager := Manager{
		Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			calls++
			if request.Method == http.MethodGet {
				return testHTTPResponse(http.StatusNotFound, ""), nil
			}
			status := http.StatusNoContent
			body := ""
			if calls == 3 {
				status = http.StatusInternalServerError
				body = `{"error":"provider_error","message":"Unable to update DNS provider."}`
			}
			return testHTTPResponse(status, body), nil
		})},
	}
	_, err := manager.callDNSAPI(t.Context(), "example.com", "203.0.113.10")
	if calls != 3 || err == nil || !strings.Contains(err.Error(), `PUT example.com A: WHMCS DNS API returned 500 Internal Server Error: {"error":"provider_error"`) {
		t.Fatalf("calls/error = %d / %v", calls, err)
	}
}

func TestDNSAPISkipsMatchingRecords(t *testing.T) {
	var requests []string
	manager := Manager{
		Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			requests = append(requests, request.Method+" "+request.URL.Path)
			value := "example.com"
			if strings.HasSuffix(request.URL.Path, "/A") {
				value = "203.0.113.10"
			}
			return testHTTPResponse(http.StatusOK, `{"values":["`+value+`"]}`), nil
		})},
	}
	changed, err := manager.callDNSAPI(t.Context(), "example.com", "203.0.113.10")
	if err != nil || changed || !reflect.DeepEqual(requests, []string{
		"GET /modules/addons/whmcs_dns/dns.php/record/example.com/A",
		"GET /modules/addons/whmcs_dns/dns.php/record/www.example.com/CNAME",
	}) {
		t.Fatalf("matching DNS changed=%t requests=%#v error=%v", changed, requests, err)
	}
}

func TestDNSAPIRepairsOnlyMissingCNAME(t *testing.T) {
	var requests []string
	manager := Manager{
		Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			var body []byte
			if request.Body != nil {
				body, _ = io.ReadAll(request.Body)
			}
			requests = append(requests, request.Method+" "+request.URL.Path+" "+string(body))
			if request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/A") {
				return testHTTPResponse(http.StatusOK, `{"values":["203.0.113.10"]}`), nil
			}
			if request.Method == http.MethodGet {
				return testHTTPResponse(http.StatusNotFound, ""), nil
			}
			return testHTTPResponse(http.StatusNoContent, ""), nil
		})},
	}
	changed, err := manager.callDNSAPI(t.Context(), "example.com", "203.0.113.10")
	if err != nil || !changed || !reflect.DeepEqual(requests, []string{
		"GET /modules/addons/whmcs_dns/dns.php/record/example.com/A ",
		"GET /modules/addons/whmcs_dns/dns.php/record/www.example.com/CNAME ",
		"DELETE /modules/addons/whmcs_dns/dns.php/record/www.example.com/A ",
		"DELETE /modules/addons/whmcs_dns/dns.php/record/www.example.com/AAAA ",
		`PUT /modules/addons/whmcs_dns/dns.php/record/www.example.com/CNAME {"values":["example.com"]}`,
	}) {
		t.Fatalf("CNAME repair changed=%t requests=%#v error=%v", changed, requests, err)
	}
}

func TestDNSPermanentErrorStopsRetries(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	service := model.Service{ID: "whmcs-123", MainDomain: "example.com", PublicIPv4: "203.0.113.10", DNSStatus: "pending"}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	manager := Manager{
		Repo: repo, dnsBackoffs: []time.Duration{0, 0, 0}, Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return testHTTPResponse(http.StatusForbidden, `{"error":"forbidden"}`), nil
		})},
	}
	manager.syncDNS(t.Context(), service.ID, service.MainDomain, service.PublicIPv4)
	got, _ := repo.Get(service.ID)
	if calls.Load() != 1 || got.DNSStatus != "error" || !strings.Contains(got.DNSLastError, "403 Forbidden") {
		t.Fatalf("permanent DNS calls=%d service=%#v", calls.Load(), got)
	}
}

func TestDNSMutationNotFoundStopsRetries(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	service := model.Service{ID: "whmcs-123", MainDomain: "example.com", PublicIPv4: "203.0.113.10", DNSStatus: "pending"}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	manager := Manager{
		Repo: repo, dnsBackoffs: []time.Duration{0, 0, 0}, Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			calls.Add(1)
			if request.Method == http.MethodGet {
				return testHTTPResponse(http.StatusNotFound, ""), nil
			}
			return testHTTPResponse(http.StatusNotFound, `{"error":"not_found"}`), nil
		})},
	}
	manager.syncDNS(t.Context(), service.ID, service.MainDomain, service.PublicIPv4)
	got, _ := repo.Get(service.ID)
	if calls.Load() != 3 || got.DNSStatus != "error" || !strings.Contains(got.DNSLastError, "404 Not Found") {
		t.Fatalf("mutation 404 calls=%d service=%#v", calls.Load(), got)
	}
}

func TestOldDNSCleanupPreservesUnrelatedAValues(t *testing.T) {
	var requests []string
	manager := Manager{
		Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			var body []byte
			if request.Body != nil {
				body, _ = io.ReadAll(request.Body)
			}
			requests = append(requests, request.Method+" "+request.URL.Path+" "+string(body))
			if request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/A") {
				return testHTTPResponse(http.StatusOK, `{"values":["203.0.113.10","198.51.100.20"]}`), nil
			}
			if request.Method == http.MethodGet {
				return testHTTPResponse(http.StatusOK, `{"values":["somewhere.example"]}`), nil
			}
			return testHTTPResponse(http.StatusNoContent, ""), nil
		})},
	}
	if err := manager.cleanupOldDNS(t.Context(), "old.example.com", "203.0.113.10"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(requests, []string{
		"GET /modules/addons/whmcs_dns/dns.php/record/old.example.com/A ",
		`PUT /modules/addons/whmcs_dns/dns.php/record/old.example.com/A {"values":["198.51.100.20"]}`,
		"GET /modules/addons/whmcs_dns/dns.php/record/www.old.example.com/CNAME ",
		"DELETE /modules/addons/whmcs_dns/dns.php/record/www.old.example.com/CNAME ",
	}) {
		t.Fatalf("old DNS cleanup requests = %#v", requests)
	}
}

func TestOldDNSCleanupDeletesSoleA(t *testing.T) {
	var mutations []string
	manager := Manager{
		Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.Method != http.MethodGet {
				mutations = append(mutations, request.Method+" "+request.URL.Path)
				return testHTTPResponse(http.StatusNoContent, ""), nil
			}
			if strings.HasSuffix(request.URL.Path, "/A") {
				return testHTTPResponse(http.StatusOK, `{"values":["203.0.113.10"]}`), nil
			}
			return testHTTPResponse(http.StatusNotFound, ""), nil
		})},
	}
	if err := manager.cleanupOldDNS(t.Context(), "old.example.com", "203.0.113.10"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(mutations, []string{"DELETE /modules/addons/whmcs_dns/dns.php/record/old.example.com/A"}) {
		t.Fatalf("old DNS mutations = %#v", mutations)
	}
}

func TestOldDNSCleanupRetriesOnce(t *testing.T) {
	var calls atomic.Int32
	var logs bytes.Buffer
	manager := Manager{
		Context: t.Context(), Config: testDNSConfig(), DNSKey: "secret", dnsCleanupDelay: time.Nanosecond,
		Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return testHTTPResponse(http.StatusInternalServerError, ""), nil
			}
			return testHTTPResponse(http.StatusNotFound, ""), nil
		})},
	}
	manager.cleanupOldDNSAsync("whmcs-123", "old.example.com", "203.0.113.10")
	for deadline := time.Now().Add(time.Second); calls.Load() < 3 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
	}
	time.Sleep(time.Millisecond)
	if calls.Load() != 3 || strings.Count(logs.String(), `"msg":"old DNS cleanup failed"`) != 1 || !strings.Contains(logs.String(), `"retry_in":"1ns"`) {
		t.Fatalf("cleanup calls=%d logs=%s", calls.Load(), logs.String())
	}
}

func TestDisabledDNSSkipsQueue(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	service := model.Service{ID: "whmcs-123", MainDomain: "example.com", PublicIPv4: "203.0.113.10"}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	manager := Manager{Repo: repo}
	got, err := manager.queueDNS(service)
	if err != nil || got.DNSStatus != "" {
		t.Fatalf("disabled DNS queue = %#v, %v", got, err)
	}
}

func TestDNSFailureDoesNotChangeRunningWorkload(t *testing.T) {
	repo := state.New(filepath.Join(t.TempDir(), "services"), filepath.Join(t.TempDir(), "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	service := model.Service{ID: "whmcs-123", State: model.Active, Phase: "running", MainDomain: "example.com", PublicIPv4: "203.0.113.10", DNSStatus: "pending"}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	manager := Manager{
		Repo: repo, dnsBackoffs: []time.Duration{0},
		Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
		Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 500, Status: "500 Internal Server Error", Body: io.NopCloser(bytes.NewReader(nil))}, nil
		})},
	}
	manager.syncDNS(t.Context(), service.ID, service.MainDomain, service.PublicIPv4)
	got, err := repo.Get(service.ID)
	if err != nil || got.DNSStatus != "error" || got.DNSLastError == "" || got.State != model.Active || got.Phase != "running" {
		t.Fatalf("service after DNS failure = %#v, %v", got, err)
	}
	if !strings.Contains(logs.String(), `"level":"ERROR"`) || !strings.Contains(logs.String(), `"attempt":1`) || !strings.Contains(logs.String(), `"method":"GET"`) || !strings.Contains(logs.String(), `"record_type":"A"`) {
		t.Fatalf("exhausted DNS log = %q", logs.String())
	}
	got.DNSStatus = "pending"
	if err := repo.Put(got); err != nil {
		t.Fatal(err)
	}
	manager.dnsTimeout = time.Millisecond
	manager.dnsHTTPClient.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		<-request.Context().Done()
		return nil, request.Context().Err()
	})
	manager.syncDNS(t.Context(), service.ID, service.MainDomain, service.PublicIPv4)
	got, _ = repo.Get(service.ID)
	if got.DNSStatus != "error" || !strings.Contains(got.DNSLastError, "deadline exceeded") || got.Phase != "running" {
		t.Fatalf("service after DNS timeout = %#v", got)
	}
}

func TestDNSRetriesAndIdempotentQueue(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	service := model.Service{ID: "whmcs-123", State: model.Active, Phase: "running", MainDomain: "example.com", PublicIPv4: "203.0.113.10", DNSStatus: "error"}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var logs bytes.Buffer
	manager := Manager{
		Context: t.Context(), Repo: repo, dnsBackoffs: []time.Duration{0, 0, 0},
		Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
		Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			call := calls.Add(1)
			if call <= 2 {
				return testHTTPResponse(http.StatusInternalServerError, ""), nil
			}
			value := service.MainDomain
			if strings.HasSuffix(request.URL.Path, "/A") {
				value = service.PublicIPv4
			}
			return testHTTPResponse(http.StatusOK, `{"values":["`+value+`"]}`), nil
		})},
	}
	if _, err := manager.queueDNS(service); err != nil {
		t.Fatal(err)
	}
	synced := false
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		got, _ := repo.Get(service.ID)
		if got.DNSStatus == "in_sync" {
			if calls.Load() != 4 || got.DNSSyncedAt == "" {
				t.Fatalf("calls/status = %d / %#v", calls.Load(), got)
			}
			synced = true
			break
		}
	}
	if !synced {
		t.Fatal("asynchronous DNS result was not persisted")
	}
	if got := strings.Count(logs.String(), `"msg":"DNS update attempt failed"`); got != 2 || !strings.Contains(logs.String(), `"attempt":2`) || !strings.Contains(logs.String(), `"retry_in":"0s"`) {
		t.Fatalf("DNS retry logs = %q", logs.String())
	}
	latest, _ := repo.Get(service.ID)
	if _, err := manager.queueDNS(latest); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		latest, _ = repo.Get(service.ID)
		if calls.Load() == 6 && latest.DNSStatus == "in_sync" {
			break
		}
	}
	if calls.Load() != 6 || latest.DNSStatus != "in_sync" {
		t.Fatalf("successful DNS deployment was not safely repeated: calls=%d service=%#v", calls.Load(), latest)
	}
}

func TestReconnectDNSCoalescesRepeatedRequests(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	service := model.Service{ID: "whmcs-123", MainDomain: "example.com", PublicIPv4: "203.0.113.10", DNSStatus: "error", DNSLastError: "previous failure"}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}, 2), make(chan struct{})
	var calls atomic.Int32
	manager := Manager{
		Context: t.Context(), Repo: repo, dnsBackoffs: []time.Duration{0},
		Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodGet {
				return testHTTPResponse(http.StatusNotFound, ""), nil
			}
			if request.Method == http.MethodPut && strings.HasSuffix(request.URL.Path, "/record/example.com/A") {
				calls.Add(1)
				started <- struct{}{}
				<-release
			}
			return &http.Response{StatusCode: http.StatusNoContent, Status: "204 No Content", Body: io.NopCloser(bytes.NewReader(nil))}, nil
		})},
	}
	if err := manager.ReconnectDNS(service.ID); err != nil {
		t.Fatal(err)
	}
	if err := manager.ReconnectDNS(service.ID); err != nil {
		t.Fatal(err)
	}
	<-started
	queued, _ := repo.Get(service.ID)
	if queued.DNSStatus != "pending" || queued.DNSLastError != "" {
		t.Fatalf("queued DNS state = %#v", queued)
	}
	close(release)
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		queued, _ = repo.Get(service.ID)
		if queued.DNSStatus == "in_sync" && calls.Load() == 1 {
			return
		}
	}
	t.Fatalf("reconnected DNS state = %#v, calls=%d", queued, calls.Load())
}

func TestDNSWorkerIsSerialAndKeepsLatestQueuedValue(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	first := model.Service{ID: "whmcs-1", MainDomain: "first.example", PublicIPv4: "203.0.113.1", DNSStatus: "pending"}
	second := model.Service{ID: "whmcs-2", MainDomain: "latest.example", PublicIPv4: "203.0.113.3", DNSStatus: "pending"}
	if err := repo.Put(first); err != nil {
		t.Fatal(err)
	}
	if err := repo.Put(second); err != nil {
		t.Fatal(err)
	}

	started, release := make(chan struct{}, 2), make(chan struct{})
	bodies := make(chan string, 2)
	var calls, active, maximum atomic.Int32
	manager := Manager{
		Context: t.Context(), Repo: repo, dnsBackoffs: []time.Duration{0},
		Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodGet {
				return testHTTPResponse(http.StatusNotFound, ""), nil
			}
			if request.Method != http.MethodPut || !strings.HasSuffix(request.URL.Path, "/A") {
				return &http.Response{StatusCode: 204, Status: "204 No Content", Body: io.NopCloser(bytes.NewReader(nil))}, nil
			}
			current := active.Add(1)
			for previous := maximum.Load(); current > previous && !maximum.CompareAndSwap(previous, current); previous = maximum.Load() {
			}
			defer active.Add(-1)
			body, _ := io.ReadAll(request.Body)
			bodies <- string(body)
			call := calls.Add(1)
			started <- struct{}{}
			if call == 1 {
				<-release
			}
			return &http.Response{StatusCode: 204, Status: "204 No Content", Body: io.NopCloser(bytes.NewReader(nil))}, nil
		})},
	}
	manager.enqueueDNS(first.ID, first.MainDomain, first.PublicIPv4)
	<-started
	manager.enqueueDNS(second.ID, "obsolete.example", "203.0.113.2")
	manager.enqueueDNS(second.ID, second.MainDomain, second.PublicIPv4)
	close(release)
	<-started

	firstBody, secondBody := <-bodies, <-bodies
	if maximum.Load() != 1 || !strings.Contains(firstBody, first.PublicIPv4) || !strings.Contains(secondBody, second.PublicIPv4) || strings.Contains(secondBody, "203.0.113.2") {
		t.Fatalf("DNS worker concurrency=%d, bodies=%q / %q", maximum.Load(), firstBody, secondBody)
	}
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		got, _ := repo.Get(second.ID)
		if got.DNSStatus == "in_sync" {
			return
		}
	}
	t.Fatal("latest queued DNS result was not persisted")
}

func TestDNSWorkerCancellationInterruptsBackoff(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	service := model.Service{ID: "whmcs-1", MainDomain: "example.com", PublicIPv4: "203.0.113.1", DNSStatus: "pending"}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	called := make(chan struct{}, 1)
	manager := Manager{
		Context: ctx, Repo: repo, dnsBackoffs: []time.Duration{0, time.Hour},
		Config: testDNSConfig(), DNSKey: "secret",
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			called <- struct{}{}
			return &http.Response{StatusCode: 500, Status: "500 Internal Server Error", Body: io.NopCloser(bytes.NewReader(nil))}, nil
		})},
	}
	manager.enqueueDNS(service.ID, service.MainDomain, service.PublicIPv4)
	<-called
	cancel()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		manager.mu.Lock()
		stopped := manager.dnsPending == nil && manager.dnsActive.id == ""
		manager.mu.Unlock()
		if stopped {
			return
		}
	}
	t.Fatal("DNS worker did not stop after cancellation")
}

func TestReconnectDNSRejectsDisabledAndMissingServices(t *testing.T) {
	root := t.TempDir()
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Put(model.Service{ID: "whmcs-123"}); err != nil {
		t.Fatal(err)
	}
	manager := Manager{Repo: repo}
	for _, test := range []struct {
		id         string
		wantStatus int
	}{{"whmcs-123", http.StatusConflict}, {"whmcs-999", http.StatusNotFound}} {
		id, wantStatus := test.id, test.wantStatus
		if id == "whmcs-999" {
			manager.Config = testDNSConfig()
		}
		err := manager.ReconnectDNS(id)
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != wantStatus {
			t.Fatalf("ReconnectDNS(%q) error = %v", id, err)
		}
	}
}

func TestInitialRoutingRecordsAsynchronousDNSResult(t *testing.T) {
	root := t.TempDir()
	socket := filepath.Join(root, "health.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	service := model.Service{
		ID: "whmcs-123", State: model.Active, Phase: "waiting_for_health", Operation: "provision", TargetDeploy: "blue", LiveDeploy: "blue",
		MainDomain: "example.com", StagingDomain: "example.staging.test", PublicIPv4: "203.0.113.10", DNSStatus: "pending",
		Deploy: map[string]model.Deploy{"blue": {Socket: socket, Health: "checking"}},
	}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	manager := Manager{
		Context: t.Context(), Repo: repo, Health: healthcheck.Checker{Path: "/health", Attempts: 1}, Notify: notify.Disabled{}, dnsBackoffs: []time.Duration{0},
		Caddy:  caddy.Adapter{Dir: filepath.Join(root, "caddy"), ActiveTemplate: "{hostnames} {\n reverse_proxy unix/" + socket + "\n}\n", ValidateCommand: []string{"true"}, ReloadCommand: []string{"true"}},
		Config: testDNSConfig(), DNSKey: "secret",
		healthAttempts: map[string]uint64{service.ID: 1},
		dnsHTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			value := service.MainDomain
			if strings.HasSuffix(request.URL.Path, "/A") {
				value = service.PublicIPv4
			}
			return testHTTPResponse(http.StatusOK, `{"values":["`+value+`"]}`), nil
		})},
	}
	manager.finishHealth(service, "provision", "request-1", 1)
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		got, _ := repo.Get(service.ID)
		if got.DNSStatus == "in_sync" {
			if got.Phase != "running" || got.Deploy["blue"].Health != "healthy" || got.DNSSyncedAt == "" {
				t.Fatalf("eventual service = %#v", got)
			}
			return
		}
	}
	t.Fatal("initial asynchronous DNS result was not recorded")
}

func TestResumeHealthSwitchesToOppositeSlot(t *testing.T) {
	root := t.TempDir()
	socket := filepath.Join(root, "green.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	service := model.Service{
		ID: "whmcs-123", State: model.Suspended, Phase: "waiting_for_health", Operation: "resume", LiveDeploy: "blue", TargetDeploy: "green", Version: "v1", TargetVersion: "v1",
		MainDomain: "example.com", StagingDomain: "example.staging.test", Package: map[string]string{"plan": "old"}, TargetPackage: map[string]string{"plan": "new"},
		Deploy: map[string]model.Deploy{"blue": {Health: "unknown"}, "green": {Socket: socket, Version: "v1", Health: "checking"}},
	}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	latest := service
	latest.MatomoID = 42
	if err := repo.Put(latest); err != nil {
		t.Fatal(err)
	}
	manager := Manager{
		Repo: repo, Health: healthcheck.Checker{Path: "/health", Attempts: 1}, Notify: notify.Disabled{}, healthAttempts: map[string]uint64{service.ID: 1},
		Caddy: caddy.Adapter{Dir: filepath.Join(root, "caddy"), ActiveTemplate: "{hostnames} {\n reverse_proxy unix/" + socket + "\n}\n", ValidateCommand: []string{"true"}, ReloadCommand: []string{"true"}},
	}
	manager.finishHealth(service, "resume", "request-1", 1)
	if _, ok := manager.healthAttempts[service.ID]; ok {
		t.Fatal("completed health attempt remained in memory")
	}
	got, err := repo.Get(service.ID)
	if err != nil || got.State != model.Active || got.Phase != "running" || got.LiveDeploy != "green" || got.MatomoID != 42 || got.Package["plan"] != "new" || got.TargetPackage != nil {
		t.Fatalf("resumed service = %#v, %v", got, err)
	}
}

func TestHealthyUpgradeRemovesOldSlotFromPersistentAndScratchStorage(t *testing.T) {
	for _, slots := range [][2]string{{"blue", "green"}, {"green", "blue"}} {
		live, target := slots[0], slots[1]
		t.Run(live+" to "+target, func(t *testing.T) {
			root := t.TempDir()
			socket := filepath.Join(root, target+".sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })}
			go server.Serve(listener)
			t.Cleanup(func() { _ = server.Close() })

			removed := false
			dockerAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
					_, _ = io.WriteString(w, `[{"Id":"old","Labels":{"au.modd.managed":"true","au.modd.service-id":"whmcs-123","au.modd.deploy":"`+live+`","au.modd.version":"v1"},"State":"running"}]`)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/old/json"):
					_, _ = io.WriteString(w, `{"Id":"old","Config":{"Labels":{"au.modd.managed":"true","au.modd.service-id":"whmcs-123"}}}`)
				case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/containers/old"):
					removed = true
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer dockerAPI.Close()
			t.Setenv("DOCKER_HOST", dockerAPI.URL)
			t.Setenv("DOCKER_API_VERSION", "1.52")
			docker, err := dockeradapter.New(config.Docker{})
			if err != nil {
				t.Fatal(err)
			}
			defer docker.Close()

			repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
			if err := repo.Init(); err != nil {
				t.Fatal(err)
			}
			service := model.Service{
				ID: "whmcs-123", State: model.Active, Phase: "waiting_for_health", Operation: "upgrade",
				LiveDeploy: live, TargetDeploy: target, Version: "v1", TargetVersion: "v2", MainDomain: "example.com",
				Dataset: model.DatasetRecord{Mountpoint: filepath.Join(root, "sites", "whmcs-123")},
				Deploy:  map[string]model.Deploy{live: {Version: "v1"}, target: {Socket: socket, Version: "v2", Health: "checking"}},
			}
			if err := repo.Put(service); err != nil {
				t.Fatal(err)
			}
			scratchRoot := filepath.Join(root, "scratch")
			oldDirs := []string{
				filepath.Join(service.Dataset.Mountpoint, live, "cache"),
				filepath.Join(scratchRoot, service.ID, live, "cache"),
			}
			for _, path := range append(oldDirs, filepath.Join(scratchRoot, service.ID, target, "cache")) {
				if err := os.MkdirAll(path, 0750); err != nil {
					t.Fatal(err)
				}
			}
			manager := Manager{
				Repo: repo, Docker: docker, ZFS: zfs.Adapter{ScratchMountpoint: scratchRoot}, Notify: notify.Disabled{},
				Health: healthcheck.Checker{Path: "/health", Attempts: 1}, healthAttempts: map[string]uint64{service.ID: 1},
				Caddy: caddy.Adapter{Dir: filepath.Join(root, "caddy"), ActiveTemplate: "{hostnames} {\n reverse_proxy unix/" + socket + "\n}\n", ValidateCommand: []string{"true"}, ReloadCommand: []string{"true"}},
			}
			manager.finishHealth(service, "upgrade", "request-1", 1)
			if !removed {
				t.Fatal("old container was not removed")
			}
			for _, path := range oldDirs {
				if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("old deployment directory %q still exists: %v", filepath.Dir(path), err)
				}
			}
			if _, err := os.Stat(filepath.Join(scratchRoot, service.ID, target, "cache")); err != nil {
				t.Fatalf("healthy target cache was removed: %v", err)
			}
			got, err := repo.Get(service.ID)
			if err != nil || got.Phase != "running" || got.LiveDeploy != target {
				t.Fatalf("completed upgrade = %#v, %v", got, err)
			}
		})
	}
}

func TestReplacementActivationRequiresHealthBeforeGoingLive(t *testing.T) {
	for _, pending := range []struct{ operation, state string }{{"provision", model.Active}, {"resume", model.Suspended}, {"resume", model.Terminated}} {
		for _, healthy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/healthy=%t", pending.operation, pending.state, healthy), func(t *testing.T) {
				root := t.TempDir()
				socket := filepath.Join(root, "health.sock")
				listener, err := net.Listen("unix", socket)
				if err != nil {
					t.Fatal(err)
				}
				server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if healthy {
						w.WriteHeader(http.StatusNoContent)
					} else {
						w.WriteHeader(http.StatusServiceUnavailable)
					}
				})}
				go server.Serve(listener)
				t.Cleanup(func() { _ = server.Close() })
				repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
				if err := repo.Init(); err != nil {
					t.Fatal(err)
				}
				service := model.Service{ID: "whmcs-123", MatomoID: 42, State: pending.state, Phase: "waiting_for_health", Operation: pending.operation,
					Version: "v1", TargetVersion: "v3", LiveDeploy: "blue", TargetDeploy: "green", MainDomain: "old.example.com",
					TargetMainDomain: "fixed.example.com", TargetStagingDomain: "fixed.staging.test", TargetPublicIPv4: "203.0.113.11",
					TargetPackage: map[string]string{"plan": "fixed"}, Deploy: map[string]model.Deploy{"green": {Socket: socket, Version: "v3", Health: "checking"}},
				}
				if err := repo.Put(service); err != nil {
					t.Fatal(err)
				}
				manager := Manager{Repo: repo, Health: healthcheck.Checker{Path: "/health", Attempts: 1}, Notify: notify.Disabled{},
					Caddy:          caddy.Adapter{Dir: filepath.Join(root, "caddy"), ActiveTemplate: "{hostnames} {\n reverse_proxy unix/" + socket + "\n}\n", ValidateCommand: []string{"true"}, ReloadCommand: []string{"true"}},
					healthAttempts: map[string]uint64{service.ID: 2},
				}
				// Even a successful result from the abandoned candidate cannot route the replacement.
				manager.finishHealth(service, pending.operation, "abandoned", 1)
				if configured, _, _, err := manager.Caddy.Status(service.ID); err != nil || configured {
					t.Fatalf("stale attempt routed service: configured=%t err=%v", configured, err)
				}
				manager.finishHealth(service, pending.operation, "replacement", 2)
				got, err := repo.Get(service.ID)
				if err != nil {
					t.Fatal(err)
				}
				configured, _, _, err := manager.Caddy.Status(service.ID)
				if err != nil {
					t.Fatal(err)
				}
				if !healthy {
					if configured || got.Phase != "failed" || got.State != pending.state || got.Version != "v1" {
						t.Fatalf("unhealthy candidate went live: %#v configured=%t", got, configured)
					}
					return
				}
				if !configured || got.State != model.Active || got.Phase != "running" || got.Version != "v3" || got.LiveDeploy != "green" || got.MainDomain != "fixed.example.com" || got.PublicIPv4 != "203.0.113.11" || got.Package["plan"] != "fixed" {
					t.Fatalf("healthy replacement: %#v configured=%t", got, configured)
				}
				content, err := os.ReadFile(manager.Caddy.Path(service.ID))
				if err != nil || !strings.Contains(string(content), "fixed.example.com") || strings.Contains(string(content), "old.example.com") {
					t.Fatalf("replacement routing=%q err=%v", content, err)
				}
			})
		}
	}
}

func TestDeployReplacementChecksImageBeforeAbandoningCandidate(t *testing.T) {
	for _, pending := range []struct{ operation, state string }{
		{"provision", model.Active}, {"upgrade", model.Active}, {"resume", model.Suspended}, {"resume", model.Terminated},
	} {
		for _, phase := range []string{"waiting_for_health", "failed"} {
			t.Run(pending.operation+"/"+pending.state+"/"+phase, func(t *testing.T) {
				root := t.TempDir()
				repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
				if err := repo.Init(); err != nil {
					t.Fatal(err)
				}
				service := model.Service{ID: "whmcs-123", State: pending.state, Phase: phase, Operation: pending.operation,
					Version: "v1", TargetVersion: "v2", MainDomain: "example.com", PublicIPv4: "203.0.113.10"}
				if err := repo.Put(service); err != nil {
					t.Fatal(err)
				}
				var checked atomic.Bool
				dockerAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/images/json") {
						checked.Store(true)
						io.WriteString(w, `[]`)
						return
					}
					t.Errorf("unexpected Docker mutation/request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}))
				defer dockerAPI.Close()
				t.Setenv("DOCKER_HOST", dockerAPI.URL)
				t.Setenv("DOCKER_API_VERSION", "1.52")
				docker, err := dockeradapter.New(config.Docker{ImageRepository: "runtime"})
				if err != nil {
					t.Fatal(err)
				}
				defer docker.Close()
				manager := Manager{Repo: repo, Docker: docker}
				for _, requested := range []struct {
					version string
					force   bool
				}{{"v3", true}, {"v1", true}, {"v1", false}} {
					if !requested.force && pending.operation == "upgrade" {
						continue
					}
					checked.Store(false)
					_, _, err = manager.Provision(t.Context(), service.ID, model.ProvisionRequest{MainDomain: service.MainDomain, PublicIPv4: service.PublicIPv4, Version: requested.version, ForceRedeploy: requested.force}, "replace")
					var apiErr *Error
					if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || !checked.Load() {
						t.Fatalf("replacement image validation: %v, checked=%t", err, checked.Load())
					}
					got, err := repo.Get(service.ID)
					if err != nil || !reflect.DeepEqual(got, service) {
						t.Fatalf("candidate changed before image validation: %#v, %v", got, err)
					}
				}
			})
		}
	}
}

func TestStopAbandonsDeploymentWaitingForHealth(t *testing.T) {
	for _, pending := range []struct{ operation, state string }{
		{"provision", model.Active}, {"upgrade", model.Active}, {"resume", model.Suspended}, {"resume", model.Terminated},
	} {
		for _, target := range []string{model.Suspended, model.Terminated} {
			t.Run(pending.operation+"/"+pending.state+"/"+target, func(t *testing.T) {
				root := t.TempDir()
				repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
				if err := repo.Init(); err != nil {
					t.Fatal(err)
				}
				var stops, removes atomic.Int32
				dockerAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
						io.WriteString(w, `[{"Id":"candidate","Labels":{"au.modd.managed":"true","au.modd.service-id":"whmcs-123","au.modd.deploy":"green"},"State":"running"}]`)
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/candidate/json"):
						io.WriteString(w, `{"Id":"candidate","Config":{"Labels":{"au.modd.managed":"true","au.modd.service-id":"whmcs-123"}}}`)
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/candidate/stop"):
						stops.Add(1)
						w.WriteHeader(http.StatusNoContent)
					case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/containers/candidate"):
						removes.Add(1)
						w.WriteHeader(http.StatusNoContent)
					default:
						http.NotFound(w, r)
					}
				}))
				defer dockerAPI.Close()
				t.Setenv("DOCKER_HOST", dockerAPI.URL)
				t.Setenv("DOCKER_API_VERSION", "1.52")
				docker, err := dockeradapter.New(config.Docker{})
				if err != nil {
					t.Fatal(err)
				}
				defer docker.Close()
				mountpoint := filepath.Join(root, "site")
				if err := os.MkdirAll(mountpoint, 0750); err != nil {
					t.Fatal(err)
				}
				data := filepath.Join(mountpoint, "customer-data")
				if err := os.WriteFile(data, []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
				service := model.Service{ID: "whmcs-123", MatomoID: 42, State: pending.state, Phase: "waiting_for_health", Operation: pending.operation,
					MainDomain: "example.com", Version: "v1", TargetVersion: "v2", LiveDeploy: "blue", TargetDeploy: "green",
					Dataset: model.DatasetRecord{Mountpoint: mountpoint}, Deploy: map[string]model.Deploy{"green": {Health: "checking"}},
					TargetPackage: map[string]string{"plan": "pending"}, TargetPublicIPv4: "203.0.113.12",
				}
				if err := repo.Put(service); err != nil {
					t.Fatal(err)
				}
				manager := Manager{Context: t.Context(), Repo: repo, Docker: docker, Metrics: metrics.Mock{}, Notify: notify.Disabled{},
					Config: config.Config{Server: config.Server{RequestTimeout: time.Second}},
					ZFS:    zfs.Adapter{ScratchMountpoint: filepath.Join(root, "scratch")},
					Caddy:  caddy.Adapter{Dir: filepath.Join(root, "caddy"), SuspensionRoot: "/suspended", ValidateCommand: []string{"true"}, ReloadCommand: []string{"true"}},
					Health: healthcheck.Checker{Attempts: 1}, healthSequence: 1, healthAttempts: map[string]uint64{service.ID: 1},
				}
				action := manager.Suspend
				if target == model.Terminated {
					action = manager.Terminate
				}
				if _, accepted, err := action(t.Context(), service.ID, "stop"); err != nil || !accepted {
					t.Fatalf("stop accepted=%t: %v", accepted, err)
				}
				for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
					got, err := repo.Get(service.ID)
					if err != nil {
						t.Fatal(err)
					}
					if got.Phase == "stopped" {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("stop did not finish: %#v", got)
					}
				}
				// A late failed health result must not revive or fail the stopped service.
				manager.finishHealth(service, pending.operation, "stale", 1)
				got, err := repo.Get(service.ID)
				if err != nil || got.State != target || got.Phase != "stopped" || got.Operation != "" || got.MatomoID != 42 || got.TargetPackage != nil || got.TargetPublicIPv4 != "" {
					t.Fatalf("stopped service: %#v, %v", got, err)
				}
				if target == model.Suspended && stops.Load() != 1 || target == model.Terminated && removes.Load() != 1 {
					t.Fatalf("stops=%d removes=%d", stops.Load(), removes.Load())
				}
				if body, err := os.ReadFile(data); err != nil || string(body) != "keep" {
					t.Fatalf("customer data changed: %q, %v", body, err)
				}
				// A subsequent resume must not reuse the abandoned attempt number.
				service.State, service.Operation, service.TargetVersion = target, "resume", "v3"
				manager.mu.Lock()
				err = repo.Put(service)
				manager.nextHealthAttempt(service.ID)
				manager.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				manager.finishHealth(service, "resume", "older-resume", 1)
				got, err = repo.Get(service.ID)
				if err != nil || got.Phase != "waiting_for_health" || got.TargetVersion != "v3" || got.Deploy["green"].Health != "checking" {
					t.Fatalf("abandoned result changed a subsequent resume: %#v, %v", got, err)
				}
			})
		}
	}
}

func TestLifecycleChangesRejectOtherBusyPhases(t *testing.T) {
	for _, phase := range []string{"provisioning", "starting", "routing", "draining", "stopping", "deleting"} {
		t.Run(phase, func(t *testing.T) {
			root := t.TempDir()
			repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
			if err := repo.Init(); err != nil {
				t.Fatal(err)
			}
			if err := repo.Put(model.Service{ID: "whmcs-123", State: model.Active, Phase: phase, Operation: "upgrade"}); err != nil {
				t.Fatal(err)
			}
			manager := Manager{Repo: repo}
			for _, action := range []func(context.Context, string, string) (*model.Status, bool, error){manager.Suspend, manager.Terminate} {
				_, _, err := action(t.Context(), "whmcs-123", "stop")
				var apiErr *Error
				if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
					t.Fatalf("%s: %v", phase, err)
				}
			}
			_, _, err := manager.Provision(t.Context(), "whmcs-123", model.ProvisionRequest{MainDomain: "example.com", PublicIPv4: "203.0.113.10", Version: "v3", ForceRedeploy: true}, "replace")
			var apiErr *Error
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
				t.Fatalf("Deploy during %s: %v", phase, err)
			}
		})
	}
}

func TestSupersededHealthResultIsIgnored(t *testing.T) {
	root := t.TempDir()
	socket := filepath.Join(root, "health.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })
	repo := state.New(filepath.Join(root, "services"), filepath.Join(root, "tombstones"))
	if err := repo.Init(); err != nil {
		t.Fatal(err)
	}
	service := model.Service{
		ID: "whmcs-123", State: model.Active, Phase: "waiting_for_health", Operation: "upgrade", LiveDeploy: "blue", TargetDeploy: "green", Version: "v1", TargetVersion: "v3",
		Deploy: map[string]model.Deploy{"green": {Socket: socket, Version: "v3", Health: "checking"}},
	}
	if err := repo.Put(service); err != nil {
		t.Fatal(err)
	}
	manager := Manager{Repo: repo, Health: healthcheck.Checker{Path: "/health", Attempts: 1}, healthAttempts: map[string]uint64{service.ID: 2}}
	manager.finishHealth(service, "upgrade", "old-request", 1)
	if manager.healthAttempts[service.ID] != 2 {
		t.Fatal("stale health result removed the current generation")
	}
	got, err := repo.Get(service.ID)
	if err != nil || got.Phase != "waiting_for_health" || got.TargetVersion != "v3" || got.Deploy["green"].Health != "checking" {
		t.Fatalf("replacement was overwritten by stale health result: %#v, %v", got, err)
	}
}

func TestServiceID(t *testing.T) {
	if err := model.ValidateServiceID("whmcs-123"); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"123", "whmcs-0", "whmcs-1/../../x"} {
		if model.ValidateServiceID(invalid) == nil {
			t.Fatalf("accepted invalid service ID %q", invalid)
		}
	}
}

func TestDeploymentContainerName(t *testing.T) {
	if got := deployment("/run/whmcs/{service_id}-{slot}/http.sock", "whmcs-123", "blue").Container; got != "WHMCS-123-blue" {
		t.Fatalf("unexpected container name %q", got)
	}
}

func TestRemoveSocketDirs(t *testing.T) {
	root := t.TempDir()
	socket := filepath.Join(root, "{service_id}-{slot}", "http.sock")
	manager := Manager{Config: config.Config{Deployment: config.Deployment{Socket: socket}}}
	for _, slot := range []string{"blue", "green"} {
		dir := filepath.Dir(deployment(socket, "whmcs-123", slot).Socket)
		if err := os.MkdirAll(dir, 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "http.sock"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	sibling := filepath.Join(root, "whmcs-123-other")
	if err := os.Mkdir(sibling, 0750); err != nil {
		t.Fatal(err)
	}
	if err := manager.removeSocketDirs("whmcs-123"); err != nil {
		t.Fatal(err)
	}
	for _, slot := range []string{"blue", "green"} {
		if _, err := os.Stat(deployment(socket, "whmcs-123", slot).Socket); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s socket was not removed", slot)
		}
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatal("socket cleanup removed an unrelated directory")
	}
}

func TestRemoveSocketDirsPreservesSharedDirectory(t *testing.T) {
	root := t.TempDir()
	socket := filepath.Join(root, "{slot}", "{service_id}.sock")
	manager := Manager{Config: config.Config{Deployment: config.Deployment{Socket: socket}}}
	for _, path := range []string{
		deployment(socket, "whmcs-123", "blue").Socket,
		deployment(socket, "whmcs-123", "green").Socket,
		deployment(socket, "whmcs-456", "blue").Socket,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := manager.removeSocketDirs("whmcs-123"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(deployment(socket, "whmcs-456", "blue").Socket); err != nil {
		t.Fatal("socket cleanup removed another service's socket")
	}
}

func TestRemoveSocketDirsWithInvertedTemplate(t *testing.T) {
	root := t.TempDir()
	socket := filepath.Join(root, "{slot}", "{service_id}", "http.sock")
	manager := Manager{Config: config.Config{Deployment: config.Deployment{Socket: socket}}}
	for _, slot := range []string{"blue", "green"} {
		path := deployment(socket, "whmcs-123", slot).Socket
		if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	other := deployment(socket, "whmcs-456", "blue").Socket
	if err := os.MkdirAll(filepath.Dir(other), 0750); err != nil {
		t.Fatal(err)
	}
	if err := manager.removeSocketDirs("whmcs-123"); err != nil {
		t.Fatal(err)
	}
	for _, slot := range []string{"blue", "green"} {
		if _, err := os.Stat(filepath.Dir(deployment(socket, "whmcs-123", slot).Socket)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s socket directory was not removed", slot)
		}
	}
	if _, err := os.Stat(filepath.Dir(other)); err != nil {
		t.Fatal("socket cleanup removed another service's directory")
	}
}
