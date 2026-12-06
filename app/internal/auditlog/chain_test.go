package auditlog

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// configureForTest configures the package-global audit logger for a test and
// registers a cleanup that closes the active log file. ConfigureFromOptions
// keeps the daily log file open for appends; on Windows an open file cannot be
// removed, so without releasing it first the t.TempDir() RemoveAll cleanup
// fails with "The process cannot access the file because it is being used by
// another process." Registering this after t.TempDir() means it runs first
// (t.Cleanup is LIFO), closing the file before the directory is removed.
func configureForTest(t *testing.T, opts ConfigOptions) {
	t.Helper()
	if err := ConfigureFromOptions(opts); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ConfigureFromOptions(ConfigOptions{}) })
}

func readChain(t *testing.T, dir string) []Record {
	t.Helper()
	dateKey := time.Now().UTC().Format("2006-01-02")
	f, err := os.Open(filepath.Join(dir, "audit-"+dateKey+".log"))
	if err != nil {
		t.Fatalf("open audit file: %v", err)
	}
	defer func() { _ = f.Close() }()
	recs, err := ParseLog(f)
	if err != nil {
		t.Fatalf("ParseLog: %v", err)
	}
	return recs
}

func appendN(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := AppendEvent(context.Background(), Record{
			Event:    EventProviderSelected,
			Resource: map[string]any{"i": i, "name": "p"},
			Outcome:  OutcomeSuccess,
		}); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}
}

func TestChain_IntactVerifies(t *testing.T) {
	dir := t.TempDir()
	key := []byte("test-integrity-key")
	configureForTest(t, ConfigOptions{Enabled: true, Dir: dir, HMACKey: key})
	appendN(t, 5)

	recs := readChain(t, dir)
	if recs[0].PrevHash != "" {
		t.Errorf("genesis prev_hash should be empty, got %q", recs[0].PrevHash)
	}
	for i, r := range recs {
		if r.Hash == "" {
			t.Errorf("record %d has empty hash", i)
		}
	}
	if idx, err := VerifyChain(recs, key, ""); idx != -1 {
		t.Fatalf("intact chain reported a break at %d: %v", idx, err)
	}
}

func TestChain_DetectsContentTampering(t *testing.T) {
	dir := t.TempDir()
	key := []byte("k")
	configureForTest(t, ConfigOptions{Enabled: true, Dir: dir, HMACKey: key})
	appendN(t, 4)

	recs := readChain(t, dir)
	recs[2].Outcome = OutcomeFailure // alter the 3rd record's content
	idx, err := VerifyChain(recs, key, "")
	if idx != 2 {
		t.Fatalf("want break at index 2, got %d (err=%v)", idx, err)
	}
}

func TestChain_DetectsDeletion(t *testing.T) {
	dir := t.TempDir()
	key := []byte("k")
	configureForTest(t, ConfigOptions{Enabled: true, Dir: dir, HMACKey: key})
	appendN(t, 4)

	recs := readChain(t, dir)
	pruned := append(recs[:1:1], recs[2:]...) // delete the 2nd record
	idx, err := VerifyChain(pruned, key, "")
	if idx != 1 {
		t.Fatalf("want break at index 1 after deletion, got %d (err=%v)", idx, err)
	}
}

func TestChain_WrongKeyFails(t *testing.T) {
	dir := t.TempDir()
	configureForTest(t, ConfigOptions{Enabled: true, Dir: dir, HMACKey: []byte("real-key")})
	appendN(t, 3)

	recs := readChain(t, dir)
	if idx, _ := VerifyChain(recs, []byte("wrong-key"), ""); idx != 0 {
		t.Fatalf("verification under the wrong key should fail at index 0, got %d", idx)
	}
}

func TestRestartContinuesChainAndSequence(t *testing.T) {
	dir := t.TempDir()
	key := []byte("k")
	configureForTest(t, ConfigOptions{Enabled: true, Dir: dir, HMACKey: key})
	appendN(t, 2)
	// A process exit drops every in-memory head; the next start must pick
	// the chain and the sequence up from disk.
	ResetForTests()
	configureForTest(t, ConfigOptions{Enabled: true, Dir: dir, HMACKey: key})
	appendN(t, 1)

	recs := readChain(t, dir)
	if idx, err := VerifyChain(recs, key, ""); idx != -1 {
		t.Fatalf("chain broke across the restart at %d: %v", idx, err)
	}
	report := CheckSequence(recs, 0)
	if len(report.Gaps) != 0 {
		t.Fatalf("sequence has gaps across the restart: %+v", report.Gaps)
	}
	if len(report.Restarts) == 0 {
		t.Fatal("no audit.started record")
	}
	restart := report.Restarts[len(report.Restarts)-1]
	if restart.Index == 0 {
		t.Fatal("the restart record has no predecessor in the log")
	}
	if want := recs[restart.Index-1].Seq; restart.LastSeq != want {
		t.Fatalf("audit.started names last_seq %d, the record before it has seq %d", restart.LastSeq, want)
	}
	if restart.Reason != AuditStartProcess {
		t.Fatalf("restart reason = %q, want %q", restart.Reason, AuditStartProcess)
	}
}

func TestChain_KeylessStillChains(t *testing.T) {
	dir := t.TempDir()
	configureForTest(t, ConfigOptions{Enabled: true, Dir: dir}) // no key
	appendN(t, 3)

	recs := readChain(t, dir)
	if idx, err := VerifyChain(recs, nil, ""); idx != -1 {
		t.Fatalf("keyless chain should verify with a nil key: %d %v", idx, err)
	}
}

func TestOTLPVerifiedTLSWithoutClientCertificate(t *testing.T) {
	requests := make(chan *http.Request, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	// Environment configuration must not downgrade an explicitly configured sink.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://127.0.0.1:4318")
	for _, tc := range []struct {
		name, endpoint, ca string
		allowed            bool
	}{
		{"trusted TLS default", strings.TrimPrefix(server.URL, "https://"), caFile, true},
		{"untrusted server", strings.TrimPrefix(server.URL, "https://"), "", false},
		{"wrong hostname", strings.Replace(server.URL, "127.0.0.1", "localhost", 1), caFile, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ConfigureOTLP(tc.endpoint, "", "", tc.ca); err != nil {
				t.Fatal(err)
			}
			defer ShutdownOTLP()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := otlpSink().Forward(ctx, Record{Event: EventProviderSelected, Outcome: OutcomeSuccess})
			if tc.allowed {
				if err != nil {
					t.Fatal(err)
				}
				select {
				case req := <-requests:
					if req.TLS == nil || req.URL.Path != "/v1/logs" {
						t.Fatalf("unexpected export: TLS=%v path=%s", req.TLS != nil, req.URL.Path)
					}
				default:
					t.Fatal("no audit record received")
				}
			} else {
				if err == nil {
					t.Fatal("unverified TLS server accepted audit record")
				}
				select {
				case <-requests:
					t.Fatal("audit record leaked to unverified server")
				default:
				}
			}
		})
	}
}

func TestOTLPPlaintextRequiresExplicitLoopbackEndpoint(t *testing.T) {
	requests := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	for _, tc := range []struct {
		name, endpoint string
		allowed        bool
	}{
		{"implicit loopback uses TLS", strings.TrimPrefix(server.URL, "http://"), false},
		{"explicit loopback HTTP", server.URL, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ConfigureOTLP(tc.endpoint, "", "", ""); err != nil {
				t.Fatal(err)
			}
			defer ShutdownOTLP()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := otlpSink().Forward(ctx, Record{Event: EventProviderSelected, Outcome: OutcomeSuccess})
			if (err == nil) != tc.allowed {
				t.Fatalf("export = %v, allowed = %v", err, tc.allowed)
			}
			select {
			case <-requests:
				if !tc.allowed {
					t.Fatal("implicit plaintext export")
				}
			default:
				if tc.allowed {
					t.Fatal("explicit loopback export missing")
				}
			}
		})
	}
	for _, endpoint := range []string{"http://example.com:4318", "http://192.168.1.1:4318", "http://[::]:4318", "ftp://127.0.0.1:4318", "https://user:pass@example.com"} {
		if err := ConfigureOTLP(endpoint, "", "", ""); err == nil {
			t.Errorf("unsafe endpoint accepted: %s", endpoint)
		}
	}
	if err := ConfigureOTLP("localhost:4318", "cert.pem", "", ""); err == nil {
		t.Fatal("partial mTLS configuration accepted")
	}
	if err := ConfigureOTLP(server.URL, "", "", "ca.pem"); err == nil {
		t.Fatal("TLS configuration accepted with plaintext")
	}
}

func TestOTLPDoesNotFollowCollectorRedirects(t *testing.T) {
	received := make(chan struct{}, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received <- struct{}{} }))
	defer target.Close()
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer collector.Close()
	if err := ConfigureOTLP(collector.URL, "", "", ""); err != nil {
		t.Fatal(err)
	}
	defer ShutdownOTLP()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := otlpSink().Forward(ctx, Record{Event: EventProviderSelected}); err == nil {
		t.Fatal("redirect reported as accepted export")
	}
	select {
	case <-received:
		t.Fatal("audit record followed redirect")
	default:
	}
}
