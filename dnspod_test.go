package dnspod

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/libdns/libdns"
	"github.com/nrdcg/dnspod-go"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSparseWriteResponses(t *testing.T) {
	const (
		created  = `{"status":{"code":"1"},"record":{"id":"42","name":"_acme-challenge","status":"enable"}}`
		modified = `{"status":{"code":"1"},"record":{"id":"18","name":"_acme-challenge","status":"enable"}}`
		failed   = `{"status":{"code":"-1","message":"update failed"}}`
		success  = `{"status":{"code":"1"}}`
	)
	type step struct{ path, deleteID, response string }
	txt := libdns.TXT{Name: "_acme-challenge", Text: "challenge-value", TTL: 10 * time.Minute}
	existing := Record{ID: "17", base: txt.RR()}
	for _, tc := range []struct {
		name   string
		write  func(*Provider, context.Context, string, []libdns.Record) ([]libdns.Record, error)
		input  libdns.Record
		wantID string
		steps  []step
	}{
		{"append", (*Provider).AppendRecords, txt, "42", []step{{"/Record.Create", "", created}}},
		{"set new", (*Provider).SetRecords, txt, "42", []step{{"/Record.Create", "", created}}},
		{"update", (*Provider).SetRecords, existing, "18", []step{{"/Record.Modify", "", modified}}},
		{"update without echoed ID", (*Provider).SetRecords, existing, "17", []step{{"/Record.Modify", "", success}}},
		{"recreate", (*Provider).SetRecords, existing, "42", []step{
			{"/Record.Modify", "", failed},
			{"/Record.Remove", "17", success},
			{"/Record.Create", "", created},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := append(tc.steps, step{"/Record.Remove", tc.wantID, success})
			client := dnspod.NewClient(dnspod.CommonParams{})
			client.HTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				if len(steps) == 0 || r.URL.Path != steps[0].path || r.PostFormValue("domain_id") != "123" {
					t.Fatalf("unexpected request: %s, remaining steps: %v", r.URL.Path, steps)
				}
				s := steps[0]
				steps = steps[1:]
				if s.deleteID == "" && (r.PostFormValue("sub_domain") != txt.Name || r.PostFormValue("record_type") != "TXT" ||
					r.PostFormValue("value") != txt.Text || r.PostFormValue("ttl") != "600") {
					t.Fatalf("unexpected TXT record in %s", s.path)
				}
				if s.deleteID != "" && r.PostFormValue("record_id") != s.deleteID {
					t.Fatalf("deleted ID %q, want %q", r.PostFormValue("record_id"), s.deleteID)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(s.response))}, nil
			})
			p := &Provider{client: client}
			got, err := tc.write(p, t.Context(), "123", []libdns.Record{tc.input})
			want := Record{ID: tc.wantID, base: txt.RR()}
			if err != nil || len(got) != 1 || got[0] != want {
				t.Fatalf("write returned %+v, %v, want %+v", got, err, want)
			}
			deleted, err := p.DeleteRecords(t.Context(), "123", got)
			if err != nil || len(deleted) != 1 || deleted[0] != want || len(steps) != 0 {
				t.Fatalf("DeleteRecords returned %+v, %v, remaining steps: %v", deleted, err, steps)
			}
		})
	}
}

func TestProviderLive(t *testing.T) {
	if os.Getenv("DNSPOD_LIVE_TEST") != "1" {
		t.Skip("set DNSPOD_LIVE_TEST=1 to modify a DNSPod test zone")
	}
	token, zone := os.Getenv("DNSPOD_TEST_TOKEN"), os.Getenv("DNSPOD_TEST_ZONE")
	if token == "" || zone == "" {
		t.Fatal("DNSPOD_TEST_TOKEN and DNSPOD_TEST_ZONE are required")
	}
	recordName := fmt.Sprintf("dnspodtest-%d", time.Now().UnixNano())

	p := &Provider{
		APIToken: token,
	}

	ctx := context.Background()

	t.Logf("Testing AppendRecords")
	records := []libdns.Record{
		Record{
			base: libdns.RR{
				Type: "TXT",
				Name: recordName,
				Data: "test-v1",
				TTL:  600 * time.Second,
			},
		},
	}
	appended, err := p.AppendRecords(ctx, zone, records)
	if err != nil {
		t.Fatalf("AppendRecords failed: %v", err)
	}
	recordID := appended[0].(Record).ID
	cleanup := appended
	t.Cleanup(func() {
		if _, err := p.DeleteRecords(ctx, zone, cleanup); err != nil {
			t.Errorf("cleanup failed: %v", err)
		}
	})
	if recordID == "" || appended[0].RR() != records[0].RR() {
		t.Fatalf("unexpected appended record: %+v", appended[0])
	}

	// SetRecords may replace the record and assign a new ID.
	t.Logf("Testing SetRecords (Update)")
	updateRecord := Record{
		ID: recordID,
		base: libdns.RR{
			Type: "TXT",
			Name: recordName,
			Data: "test-v2",
			TTL:  600 * time.Second,
		},
	}

	updated, err := p.SetRecords(ctx, zone, []libdns.Record{updateRecord})
	if err != nil {
		t.Fatalf("SetRecords Update failed: %v", err)
	}
	cleanup = updated
	if updated[0].(Record).ID == "" || updated[0].RR() != updateRecord.RR() {
		t.Fatalf("unexpected updated record: %+v", updated[0])
	}

	// Since the response from API might be sparse, we verify by fetching again
	t.Logf("Verifying update via GetRecords")
	got, err := p.GetRecords(ctx, zone)
	if err != nil {
		t.Fatalf("GetRecords for verification failed: %v", err)
	}

	found := false
	for _, r := range got {
		if r.RR().Name == recordName && r.RR().Data == "test-v2" {
			found = true
			t.Logf("Found updated record: %+v", r)
			break
		}
	}
	if !found {
		t.Errorf("Updated record not found or value mismatch")
	} else {
		t.Logf("Update success!")
	}
}
