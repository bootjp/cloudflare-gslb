package gslb

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bootjp/cloudflare-gslb/config"
	hcmock "github.com/bootjp/cloudflare-gslb/pkg/healthcheck/mock"
	"github.com/bootjp/cloudflare-gslb/pkg/notifier"
	"github.com/bootjp/cloudflare-gslb/pkg/priority"
	"github.com/bootjp/cloudflare-gslb/pkg/webui"
	"github.com/cloudflare/cloudflare-go/v7/dns"
)

// The supplied DSN must point to a disposable test database.
func TestWebPriorityReachesDNSCheck(t *testing.T) {
	dsn := os.Getenv("GSLB_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set GSLB_TEST_POSTGRES_DSN to a disposable PostgreSQL database")
	}
	ctx := context.Background()
	webStore := openPriorityTestStore(t, dsn)
	checkStore := openPriorityTestStore(t, dsn)
	origin := config.OriginConfig{
		Name: "app.example.com", ZoneName: "default", RecordType: "CNAME",
		CNAMETargets: []config.CNAMETarget{
			{Name: "primary", Priority: 100, Target: "primary.example.net", ProbeURL: "https://primary-probe.example.net/"},
			{Name: "backup", Priority: 0, Target: "backup.example.net", ProbeURL: "https://backup-probe.example.net/"},
		},
	}
	s, dnsMock := createTestService(origin)
	s.config.CloudflareZoneIDs = []config.ZoneConfig{{Name: "default", ZoneID: t.Name()}}
	records, err := priority.Records(s.config)
	if err != nil {
		t.Fatal(err)
	}
	record := records[0]
	assertSaveWaitsForCheck(t, webStore, checkStore, record)
	s.priorityStore = checkStore
	s.priorityRecords = map[[3]string]priority.Record{recordKey(origin): record}

	current := origin.CNAMETargets[0].Target
	dnsMock.GetDNSRecordsFunc = func(context.Context, string, string) ([]dns.RecordResponse, error) {
		if current == "" {
			return nil, nil
		}
		return []dns.RecordResponse{{ID: "record", Type: dns.RecordResponseTypeCNAME, Content: current}}, nil
	}
	dnsMock.UpdateDNSRecordFunc = func(_ context.Context, id, _, _ string, value string) (dns.RecordResponse, error) {
		current = value
		return dns.RecordResponse{ID: id, Type: dns.RecordResponseTypeCNAME, Content: value}, nil
	}
	checker := hcmock.NewCheckerMock(func(string) error { return nil })

	handler, err := webui.New(webStore, records, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		r.Host = "127.0.0.1:8080"
		r.RemoteAddr = "127.0.0.1:45000"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		return response
	}

	page := request(http.MethodGet, "/", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("GET status = %d", page.Code)
	}
	field := func(name string) string {
		t.Helper()
		match := regexp.MustCompile(`name="` + name + `" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
		if len(match) != 2 {
			t.Fatalf("missing form field %s", name)
		}
		return match[1]
	}
	values := url.Values{
		"action": {"save"}, "csrf": {field("csrf")}, "revision": {field("revision")},
		"group": {"0", "100"},
	}
	path := "/records/" + record.ID
	if response := request(http.MethodPost, path, values); response.Code != http.StatusSeeOther {
		t.Fatalf("save status = %d, body = %s", response.Code, response.Body)
	}
	if response := request(http.MethodPost, path, values); response.Code != http.StatusConflict {
		t.Fatalf("stale save status = %d", response.Code)
	}
	if err := s.reconcileOrigin(ctx, origin, checker); err != nil {
		t.Fatal(err)
	}
	if current != origin.CNAMETargets[1].Target {
		t.Fatalf("DNS target = %s, want backup", current)
	}

	page = request(http.MethodGet, "/", nil)
	values.Set("action", "reset")
	values.Set("revision", field("revision"))
	if response := request(http.MethodPost, path, values); response.Code != http.StatusSeeOther {
		t.Fatalf("reset status = %d, body = %s", response.Code, response.Body)
	}
	state, err := checkStore.Read(ctx, record)
	if err != nil || state.Order != nil {
		t.Fatalf("reset not visible to check process: %+v, %v", state, err)
	}
	backup := origin.CNAMETargets[1]
	updatePause := func(action string) {
		t.Helper()
		page = request(http.MethodGet, "/", nil)
		values.Set("revision", field("revision"))
		values.Set("action", action+":"+backup.Target)
		if response := request(http.MethodPost, path, values); response.Code != http.StatusSeeOther {
			t.Fatalf("%s status = %d, body = %s", action, response.Code, response.Body)
		}
	}
	dnsMock.DeleteDNSRecordFunc = func(_ context.Context, id string) error {
		if id != "record" {
			return errors.New("unexpected DNS record ID")
		}
		current = ""
		return nil
	}
	dnsMock.CreateDNSRecordFunc = func(_ context.Context, _, _, value string) (dns.RecordResponse, error) {
		current = value
		return dns.RecordResponse{ID: "record", Type: dns.RecordResponseTypeCNAME, Content: value}, nil
	}
	updatePause("pause")
	failingAlternative := hcmock.NewCheckerMock(func(probe string) error {
		if probe == backup.ProbeURL {
			t.Error("paused destination was probed")
		}
		return errors.New("unhealthy alternative")
	})
	if err := s.reconcileOrigin(ctx, origin, failingAlternative); err != nil || current != "" {
		t.Fatalf("paused CNAME remained published: %q, %v", current, err)
	}
	updatePause("resume")
	if err := s.reconcileOrigin(ctx, origin, checker); err != nil || current != origin.CNAMETargets[0].Target {
		t.Fatalf("withdrawn CNAME was not restored: %q, %v", current, err)
	}
	// Simulate a DELETE accepted by the provider whose result becomes visible
	// only after the operator has resumed and a healthy CNAME was read again.
	ambiguousDelete := errors.New("missing DELETE response")
	current = backup.Target
	dnsMock.DeleteDNSRecordFunc = func(context.Context, string) error { return ambiguousDelete }
	updatePause("pause")
	if err := s.reconcileOrigin(ctx, origin, failingAlternative); !errors.Is(err, ambiguousDelete) {
		t.Fatalf("withdrawal did not report the ambiguous result: %v", err)
	}
	updatePause("resume")
	if err := s.reconcileOrigin(ctx, origin, checker); err != nil || current != backup.Target {
		t.Fatalf("resume should retain the still-published backup: %q, %v", current, err)
	}
	current = ""
	events := make(chan notifier.FailoverEvent, 2)
	s.notifiers = []notifier.Notifier{notifierFunc(func(_ context.Context, event notifier.FailoverEvent) error {
		events <- event
		return nil
	})}
	if err := s.reconcileOrigin(ctx, origin, checker); err != nil || current != origin.CNAMETargets[0].Target {
		t.Fatalf("late deletion was not repaired: %q, %v", current, err)
	}
	select {
	case event := <-events:
		if event.NewIP != origin.CNAMETargets[0].Target {
			t.Fatalf("unexpected restoration notification: %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("restoration notification was not sent")
	}
	if err := s.reconcileOrigin(ctx, origin, checker); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-events:
		t.Fatalf("restoration notification sent again: %+v", event)
	case <-time.After(50 * time.Millisecond):
	}
	if err := checkStore.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileOrigin(ctx, origin, checker); err == nil {
		t.Fatal("check continued without access to PostgreSQL")
	}
}

func openPriorityTestStore(t *testing.T, dsn string) *priority.Store {
	t.Helper()
	store, err := priority.Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func assertSaveWaitsForCheck(t *testing.T, webStore, checkStore *priority.Store, record priority.Record) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	locked := make(chan priority.State, 1)
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- checkStore.WithOrder(ctx, record, func(_ context.Context, state priority.State, _ func(context.Context) error) error {
			locked <- state
			<-release
			return nil
		})
	}()

	var state priority.State
	select {
	case state = <-locked:
	case err := <-done:
		t.Fatalf("lock priority for check: %v", err)
	}
	saveCtx, stopSave := context.WithTimeout(ctx, 150*time.Millisecond)
	err := webStore.Save(saveCtx, record, state.Revision, []int{0, 100})
	expired := saveCtx.Err() == context.DeadlineExceeded
	stopSave()
	close(release)
	if checkErr := <-done; checkErr != nil {
		t.Fatal(checkErr)
	}
	if err == nil || !expired {
		t.Fatalf("save should wait for the in-flight check, got %v", err)
	}
}
