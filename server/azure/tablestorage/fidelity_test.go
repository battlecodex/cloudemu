package tablestorage_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/data/aztables"

	"github.com/stackshy/cloudemu/v2"
	azureserver "github.com/stackshy/cloudemu/v2/server/azure"
)

func newTableClient(t *testing.T, table string) (*aztables.Client, *httptest.Server) {
	t.Helper()

	cloudP := cloudemu.NewAzure()
	srv := azureserver.New(azureserver.Drivers{TableStorage: cloudP.TableStorage})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	svc, err := aztables.NewServiceClientWithNoCredential(ts.URL+"/", &aztables.ClientOptions{
		ClientOptions: policy.ClientOptions{Transport: ts.Client(), Retry: policy.RetryOptions{MaxRetries: -1}},
	})
	if err != nil {
		t.Fatalf("NewServiceClientWithNoCredential: %v", err)
	}
	if _, err := svc.CreateTable(context.Background(), table, nil); err != nil {
		t.Fatalf("CreateTable: %v", err)
	}

	return svc.NewClient(table), ts
}

func addEntity(t *testing.T, client *aztables.Client, pk, rk string, extra map[string]any) {
	t.Helper()

	e := map[string]any{"PartitionKey": pk, "RowKey": rk}
	for k, v := range extra {
		e[k] = v
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal entity: %v", err)
	}
	if _, err := client.AddEntity(context.Background(), b, nil); err != nil {
		t.Fatalf("AddEntity %s/%s: %v", pk, rk, err)
	}
}

func listRowKeys(t *testing.T, client *aztables.Client, filter string) ([]string, error) {
	t.Helper()

	pager := client.NewListEntitiesPager(&aztables.ListEntitiesOptions{Filter: &filter})
	var rks []string
	for pager.More() {
		page, err := pager.NextPage(context.Background())
		if err != nil {
			return nil, err
		}
		for _, raw := range page.Entities {
			var e map[string]any
			if err := json.Unmarshal(raw, &e); err != nil {
				t.Fatalf("unmarshal entity: %v", err)
			}
			if rk, ok := e["RowKey"].(string); ok {
				rks = append(rks, rk)
			}
		}
	}
	return rks, nil
}

// TestQueryFilterActuallyFilters covers #266: a supported eq/and $filter must
// narrow the result set rather than degrade to match-all.
func TestQueryFilterActuallyFilters(t *testing.T) {
	client, _ := newTableClient(t, "flt")
	addEntity(t, client, "org", "alice", nil)
	addEntity(t, client, "org", "bob", nil)
	addEntity(t, client, "other", "carol", nil)

	rks, err := listRowKeys(t, client, "PartitionKey eq 'org' and RowKey eq 'alice'")
	if err != nil {
		t.Fatalf("filtered list: %v", err)
	}
	if len(rks) != 1 || rks[0] != "alice" {
		t.Fatalf("eq/and filter = %v, want [alice]", rks)
	}

	rks, err = listRowKeys(t, client, "PartitionKey eq 'nope'")
	if err != nil {
		t.Fatalf("no-match list: %v", err)
	}
	if len(rks) != 0 {
		t.Fatalf("no-match filter = %v, want []", rks)
	}

	// Extra whitespace between tokens is tolerated (not rejected as unsupported).
	rks, err = listRowKeys(t, client, "PartitionKey  eq  'org'")
	if err != nil {
		t.Fatalf("whitespace filter: %v", err)
	}
	if len(rks) != 2 {
		t.Fatalf("whitespace filter = %v, want 2 rows", rks)
	}
}

// TestQueryRangeAndLogicalFilters covers the full OData grammar: comparison
// operators (gt/ge/lt/le/ne), logical or/and/not, and parentheses.
func TestQueryRangeAndLogicalFilters(t *testing.T) {
	client, _ := newTableClient(t, "flt2")
	addEntity(t, client, "org", "alice", map[string]any{"Age": 30})
	addEntity(t, client, "org", "bob", map[string]any{"Age": 20})
	addEntity(t, client, "org", "carol", map[string]any{"Age": 25})

	sorted := func(rks []string) []string { sort.Strings(rks); return rks }

	cases := []struct {
		filter string
		want   []string
	}{
		{"Age gt 25", []string{"alice"}},
		{"Age ge 25", []string{"alice", "carol"}},
		{"Age lt 25", []string{"bob"}},
		{"Age ne 25", []string{"alice", "bob"}},
		{"Age gt 20 and Age lt 30", []string{"carol"}},
		{"Age lt 25 or Age gt 25", []string{"alice", "bob"}},
		{"not (Age eq 25)", []string{"alice", "bob"}},
	}

	for _, tc := range cases {
		rks, err := listRowKeys(t, client, tc.filter)
		if err != nil {
			t.Fatalf("filter %q: %v", tc.filter, err)
		}

		if got := sorted(rks); !equalStrings(got, tc.want) {
			t.Errorf("filter %q = %v, want %v", tc.filter, got, tc.want)
		}
	}
}

// TestQueryMalformedFilterRejected: a syntactically broken $filter is a 400,
// not a silent match-all.
func TestQueryMalformedFilterRejected(t *testing.T) {
	client, _ := newTableClient(t, "flt3")
	addEntity(t, client, "org", "alice", map[string]any{"Age": 30})

	if _, err := listRowKeys(t, client, "Age gt"); err == nil {
		t.Fatal("malformed $filter 'Age gt' returned no error")
	} else if !strings.Contains(err.Error(), "InvalidInput") {
		t.Fatalf("error = %v, want InvalidInput (400)", err)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}

// TestGetEntitySingleKeyPredicateRejected covers #266: a key predicate that
// names only one of the two keys is malformed → 400, not a 404 not-found.
func TestGetEntitySingleKeyPredicateRejected(t *testing.T) {
	client, ts := newTableClient(t, "kpt")
	addEntity(t, client, "org", "alice", nil)

	status := func(path string) int {
		req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Accept", "application/json")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if code := status("/kpt(PartitionKey='org')"); code != http.StatusBadRequest {
		t.Fatalf("single-key predicate status = %d, want 400", code)
	}
	if code := status("/kpt(PartitionKey='org',RowKey='alice')"); code != http.StatusOK {
		t.Fatalf("both-keys predicate status = %d, want 200", code)
	}
}

// TestWholeDoubleRoundTrip covers #2579: a Double with a whole value (1.0)
// keeps its decimal point on POST echo, GET, and query, while an integer (1)
// stays an integer without a decimal point.
func TestWholeDoubleRoundTrip(t *testing.T) {
	_, ts := newTableClient(t, "nums")

	postBody := `{"PartitionKey":"p","RowKey":"1","d":1.0,"z":0.0,"n":-2.0,"f":1.5,"i":1,"t":3,"t@odata.type":"Edm.Double"}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/nums", strings.NewReader(postBody))
	if err != nil {
		t.Fatalf("new POST request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("POST entity: %v", err)
	}

	postRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST status = %d (%s), want 201", resp.StatusCode, postRaw)
	}

	assertWholeDoubleJSON(t, "POST", string(postRaw))

	getReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/nums(PartitionKey='p',RowKey='1')", nil)
	if err != nil {
		t.Fatalf("new GET request: %v", err)
	}

	getReq.Header.Set("Accept", "application/json")

	getResp, err := ts.Client().Do(getReq)
	if err != nil {
		t.Fatalf("GET entity: %v", err)
	}

	getRaw, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()

	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d (%s), want 200", getResp.StatusCode, getRaw)
	}

	assertWholeDoubleJSON(t, "GET", string(getRaw))

	qReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/nums()", nil)
	if err != nil {
		t.Fatalf("new query request: %v", err)
	}

	qReq.Header.Set("Accept", "application/json")

	qResp, err := ts.Client().Do(qReq)
	if err != nil {
		t.Fatalf("query entities: %v", err)
	}

	qRaw, _ := io.ReadAll(qResp.Body)
	qResp.Body.Close()

	if qResp.StatusCode != http.StatusOK {
		t.Fatalf("query status = %d (%s), want 200", qResp.StatusCode, qRaw)
	}

	assertWholeDoubleJSON(t, "QUERY", string(qRaw))
}

func assertWholeDoubleJSON(t *testing.T, label, body string) {
	t.Helper()

	for _, want := range []string{`"d":1.0`, `"z":0.0`, `"n":-2.0`, `"f":1.5`, `"t":3.0`} {
		if !strings.Contains(body, want) {
			t.Errorf("%s body missing %s: %s", label, want, body)
		}
	}

	if !strings.Contains(body, `"i":1,`) && !strings.Contains(body, `"i":1}`) {
		t.Errorf("%s body did not keep integer \"i\":1: %s", label, body)
	}
}

// TestWholeDoubleBatchInsert covers #2579 on the $batch insert path.
func TestWholeDoubleBatchInsert(t *testing.T) {
	_, ts := newTableClient(t, "batchnums")

	contentType, body := buildRawBatch(t, "batchnums", [][]byte{
		[]byte(`{"PartitionKey":"p","RowKey":"1","x":1.0,"i":1}`),
	})

	postRawBatch(t, ts.URL, contentType, body)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, ts.URL+"/batchnums(PartitionKey='p',RowKey='1')", nil)
	if err != nil {
		t.Fatalf("new GET request: %v", err)
	}

	req.Header.Set("Accept", "application/json")

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET entity: %v", err)
	}

	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d (%s), want 200", resp.StatusCode, raw)
	}

	got := string(raw)
	if !strings.Contains(got, `"x":1.0`) {
		t.Errorf("batch GET body missing \"x\":1.0: %s", got)
	}

	if !strings.Contains(got, `"i":1,`) && !strings.Contains(got, `"i":1}`) {
		t.Errorf("batch GET body did not keep integer \"i\":1: %s", got)
	}
}
