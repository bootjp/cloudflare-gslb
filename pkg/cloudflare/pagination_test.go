package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	cf "github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/option"
)

func TestReplaceRecordsIncludesLaterPages(t *testing.T) {
	var deleted []string
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			query := r.URL.Query()
			if query.Get("name.exact") != "www.example.com" || query.Get("type") != "A" {
				t.Errorf("DNS record filters were lost: %v", query)
			}
			page := query.Get("page")
			pages = append(pages, page)
			switch page {
			case "1":
				fmt.Fprint(w, `{"success":true,"result":[{"id":"active","content":"192.0.2.1"}],"result_info":{"page":1,"per_page":100,"total_pages":2}}`)
			case "2":
				fmt.Fprint(w, `{"success":true,"result":[{"id":"paused","content":"192.0.2.2"}],"result_info":{"page":2,"per_page":100,"total_pages":2}}`)
			default:
				t.Errorf("unexpected page %s", page)
				w.WriteHeader(http.StatusBadRequest)
			}
		case http.MethodDelete:
			deleted = append(deleted, r.URL.Path)
			fmt.Fprint(w, `{"success":true,"result":{"id":"paused"}}`)
		default:
			t.Errorf("unexpected %s request", r.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	api := cf.NewClient(option.WithAPIToken("test"), option.WithBaseURL(srv.URL+"/"), option.WithMaxRetries(0))
	client := &DNSClient{api: api.DNS.Records, zoneID: "zone"}
	if err := client.ReplaceRecords(context.Background(), "www.example.com", "A", []string{"192.0.2.1"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pages, []string{"1", "2"}) {
		t.Fatalf("pages = %v", pages)
	}
	if !slices.Equal(deleted, []string{"/zones/zone/dns_records/paused"}) {
		t.Fatalf("deleted records = %v", deleted)
	}
}

func TestReplaceRecordsChecksLockBeforeEveryWrite(t *testing.T) {
	writes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"success":true,"result":[]}`)
			return
		}
		writes++
		fmt.Fprint(w, `{"success":true,"result":{"id":"created"}}`)
	}))
	defer srv.Close()
	api := cf.NewClient(option.WithAPIToken("test"), option.WithBaseURL(srv.URL+"/"))
	client := &DNSClient{api: api.DNS.Records, zoneID: "zone"}
	checks := 0
	lost := errors.New("lock lost")
	ctx := WithMutationGuard(context.Background(), func(context.Context) error {
		checks++
		if checks > 1 {
			return lost
		}
		return nil
	})
	err := client.ReplaceRecords(ctx, "www.example.com", "A", []string{"192.0.2.1", "192.0.2.2"})
	if !errors.Is(err, lost) || writes != 1 || checks != 2 {
		t.Fatalf("writes=%d guard calls=%d error=%v", writes, checks, err)
	}
}

func TestGetDNSRecordsContinuesWithoutPageMetadata(t *testing.T) {
	for _, repeats := range []bool{false, true} {
		t.Run(fmt.Sprintf("repeats=%t", repeats), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Query().Get("page") {
				case "1":
					fmt.Fprint(w, `{"success":true,"result":[{"id":"first","content":"192.0.2.1"}]}`)
				case "2":
					if repeats {
						fmt.Fprint(w, `{"success":true,"result":[{"id":"first","content":"192.0.2.1"}]}`)
						return
					}
					fmt.Fprint(w, `{"success":true,"result":[{"id":"paused","content":"192.0.2.2"}]}`)
				case "3":
					if repeats {
						t.Error("repeated page did not stop the read")
					}
					fmt.Fprint(w, `{"success":true,"result":[]}`)
				default:
					t.Error("unexpected DNS list page")
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			api := cf.NewClient(option.WithAPIToken("test"), option.WithBaseURL(srv.URL+"/"), option.WithMaxRetries(0))
			client := &DNSClient{api: api.DNS.Records, zoneID: "zone"}
			records, err := client.GetDNSRecords(context.Background(), "www.example.com", "A")
			if repeats {
				if err == nil || len(records) != 0 {
					t.Fatalf("incomplete records returned: %v, %v", records, err)
				}
				return
			}
			if err != nil || len(records) != 2 || records[1].ID != "paused" {
				t.Fatalf("later page missing: %v, %v", records, err)
			}
		})
	}
}

func TestGuardedDNSWriteDoesNotFollowRedirect(t *testing.T) {
	var redirected atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			redirected.Store(true)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	api := cf.NewClient(option.WithAPIToken("test"), option.WithBaseURL(srv.URL+"/"))
	client := &DNSClient{api: api.DNS.Records, zoneID: "zone"}
	ctx := WithMutationGuard(context.Background(), func(context.Context) error { return nil })
	err := client.DeleteDNSRecord(ctx, "paused")
	if !errors.Is(err, errMutationRedirect) || redirected.Load() {
		t.Fatalf("redirected = %t, error = %v", redirected.Load(), err)
	}
}

func TestGuardedDNSClientUsesFreshHTTP1Connections(t *testing.T) {
	type observation struct {
		protocol string
		address  string
	}
	observed := make(chan observation, 2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- observation{protocol: r.Proto, address: r.RemoteAddr}
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	client := newMutationHTTPClient(server.Client().Transport)
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.ResponseHeaderTimeout != 10*time.Minute {
		t.Fatalf("guarded client lost the SDK's response header timeout: %#v", client.Transport)
	}
	for range 2 {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodDelete, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	first, second := <-observed, <-observed
	if first.protocol != "HTTP/1.1" || second.protocol != "HTTP/1.1" || first.address == second.address {
		t.Fatalf("expected separate HTTP/1.1 connections, got %+v and %+v", first, second)
	}
}
