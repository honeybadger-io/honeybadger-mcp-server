package hbmcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/honeybadger-io/honeybadger-mcp-server/internal/config"
	"github.com/mark3labs/mcp-go/server"
)

// mergeAPI serves two faults and records merges. readError, when set, answers
// reads of the fault ids it names.
type mergeAPI struct {
	reads     int
	merges    []string
	readError map[string]func(http.ResponseWriter)
}

func (a *mergeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		body, _ := io.ReadAll(r.Body)
		a.merges = append(a.merges, r.URL.Path+" "+strings.TrimSpace(string(body)))
		v3JSON(w, http.StatusAccepted, `{"data":{"batch_id":"WksB67FpRY3bZQ","source_id":"201","target_id":"202"}}`)
		return
	}
	a.reads++
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	if fail := a.readError[id]; fail != nil {
		fail(w)
		return
	}
	v3JSON(w, http.StatusOK, map[string]string{
		"201": `{"data":{"id":"201","project_id":"Xk9mZp","klass":"TimeoutError","message":"took too long","environment":"production","notices_count":12}}`,
		"202": `{"data":{"id":"202","project_id":"Xk9mZp","klass":"Net::ReadTimeout","message":"read failed","environment":"staging","notices_count":340}}`,
	}[id])
}

func newMergeServer(t *testing.T, api *mergeAPI) *server.MCPServer {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return NewServer(&config.Config{
		AuthToken: "test-token", APIURL: srv.URL, LogLevel: "error", TransportMode: config.TransportStdio,
	}, "test")
}

func mergeArgs() map[string]any {
	return map[string]any{"project_id": "Xk9mZp", "fault_id": "201", "target_fault_id": "202"}
}

// Swapping the ids destroys the fault the caller meant to keep, so the preview
// has to describe both faults and say which one goes.
func TestMergeFaultsPreviewsBothFaultsWithoutMerging(t *testing.T) {
	api := &mergeAPI{}
	text, isErr := callTool(t, newMergeServer(t, api), context.Background(), "merge_faults", mergeArgs())
	if isErr || !strings.HasPrefix(text, "Not merged.") || len(api.merges) != 0 {
		t.Fatalf("isError=%v merges=%v text=%q", isErr, api.merges, text)
	}
	source := `merge fault 201 (TimeoutError: "took too long", production, 12 notices)`
	target := `into fault 202 (Net::ReadTimeout: "read failed", staging, 340 notices)`
	if !strings.Contains(text, source+" "+target) {
		t.Errorf("preview must name the source, then the target: %q", text)
	}
	if !confirmTokenPattern.MatchString(text) {
		t.Errorf("preview has no token: %q", text)
	}
}

func TestMergeFaultsMergesSourceIntoTargetOnceConfirmed(t *testing.T) {
	api := &mergeAPI{}
	s := newMergeServer(t, api)
	text, _ := callTool(t, s, context.Background(), "merge_faults", mergeArgs())
	m := confirmTokenPattern.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("preview has no token: %q", text)
	}
	api.reads = 0

	text, isErr := callTool(t, s, context.Background(), "merge_faults", withArg(mergeArgs(), "confirm", m[1]))
	if isErr {
		t.Fatalf("confirmed merge failed: %q", text)
	}
	want := `/v3/projects/Xk9mZp/faults/201/merge {"target_fault_id":"202"}`
	if len(api.merges) != 1 || api.merges[0] != want || api.reads != 0 {
		t.Errorf("merges = %q, reads = %d; want one %q and no reads", api.merges, api.reads, want)
	}
	var got struct {
		Status   string `json:"status"`
		BatchID  string `json:"batch_id"`
		SourceID string `json:"source_id"`
		TargetID string `json:"target_id"`
	}
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("result isn't JSON: %q", text)
	}
	if got.Status != "queued" || got.BatchID != "WksB67FpRY3bZQ" || got.SourceID != "201" || got.TargetID != "202" {
		t.Errorf("result = %+v", got)
	}
}

// A token approves one direction: it must not work with the ids swapped.
func TestMergeFaultsRefusesATokenForTheOtherDirection(t *testing.T) {
	api := &mergeAPI{}
	s := newMergeServer(t, api)
	text, _ := callTool(t, s, context.Background(), "merge_faults", mergeArgs())
	m := confirmTokenPattern.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("preview has no token: %q", text)
	}
	text, _ = callTool(t, s, context.Background(), "merge_faults", map[string]any{
		"project_id": "Xk9mZp", "fault_id": "202", "target_fault_id": "201", "confirm": m[1]})
	if len(api.merges) != 0 || !strings.Contains(text, "invalid or expired") {
		t.Errorf("merges = %q text = %q", api.merges, text)
	}
}

func TestMergeFaultsRefusesAFaultIntoItself(t *testing.T) {
	api := &mergeAPI{}
	text, isErr := callTool(t, newMergeServer(t, api), context.Background(), "merge_faults",
		withArg(mergeArgs(), "target_fault_id", "201"))
	if !isErr || !strings.Contains(text, "into itself") || confirmTokenPattern.MatchString(text) {
		t.Errorf("isError=%v text=%q", isErr, text)
	}
}

// Either fault missing or already merged away fails the preview, with no token.
func TestMergeFaultsPreviewFailsWhenEitherFaultCannotBeFound(t *testing.T) {
	notFound := func(w http.ResponseWriter) {
		v3JSON(w, http.StatusNotFound, `{"error":{"code":"not_found","message":"Resource not found"}}`)
	}
	merged := func(w http.ResponseWriter) {
		w.Header().Set("Location", "/v3/projects/Xk9mZp/faults/999")
		w.WriteHeader(http.StatusMovedPermanently)
	}
	for name, fail := range map[string]func(http.ResponseWriter){"not found": notFound, "merged away": merged} {
		for _, id := range []string{"201", "202"} {
			t.Run(name+" "+id, func(t *testing.T) {
				api := &mergeAPI{readError: map[string]func(http.ResponseWriter){id: fail}}
				text, isErr := callTool(t, newMergeServer(t, api), context.Background(), "merge_faults", mergeArgs())
				if !isErr || !strings.Contains(text, "Failed to look up fault "+id) || confirmTokenPattern.MatchString(text) {
					t.Errorf("isError=%v text=%q", isErr, text)
				}
			})
		}
	}
}

// A write-only token may merge but not read, so it previews by id.
func TestMergeFaultsPreviewsByIDForWriteOnlyTokens(t *testing.T) {
	refused := func(w http.ResponseWriter) {
		v3JSON(w, http.StatusForbidden, `{"error":{"code":"insufficient_scope","message":"Insufficient scope","details":{"required_scope":"faults:read"}}}`)
	}
	api := &mergeAPI{readError: map[string]func(http.ResponseWriter){"201": refused, "202": refused}}
	text, isErr := callTool(t, newMergeServer(t, api), context.Background(), "merge_faults", mergeArgs())
	if isErr || !strings.Contains(text, "merge fault 201 into fault 202") || !strings.Contains(text, "not allowed to read") {
		t.Errorf("isError=%v text=%q", isErr, text)
	}
	if !confirmTokenPattern.MatchString(text) {
		t.Errorf("preview has no token: %q", text)
	}
}
