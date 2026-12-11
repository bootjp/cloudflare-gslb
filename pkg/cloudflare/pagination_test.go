package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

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
